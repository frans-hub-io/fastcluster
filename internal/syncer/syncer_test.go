// Copyright The FastCluster Authors.
// SPDX-License-Identifier: Apache-2.0

package syncer

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"math/rand/v2"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	admissionv1 "k8s.io/api/admissionregistration/v1"
	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/watch"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/cluster"
	"sigs.k8s.io/controller-runtime/pkg/config"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
	"sigs.k8s.io/controller-runtime/pkg/metrics"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	"github.com/frans-hub-io/fastcluster/api/v1beta1"
	"github.com/frans-hub-io/fastcluster/internal/controlplane"
	"github.com/frans-hub-io/fastcluster/internal/names"
	"github.com/frans-hub-io/fastcluster/internal/pki"
	"github.com/frans-hub-io/fastcluster/internal/testenv"
	"github.com/frans-hub-io/fastcluster/internal/translate"
)

var (
	scheme        = runtime.NewScheme()
	hostConfig    *rest.Config
	hostAPI       client.Client
	virtualConfig *rest.Config
	virtualAPI    client.Client
	virtualEnv    *envtest.Environment
	haveServers   bool
	clusters      atomic.Int64
	serverDir     string
)

func TestMain(m *testing.M) {
	ctrl.SetLogger(zap.New(zap.WriteTo(os.Stderr)))
	_ = clientgoscheme.AddToScheme(scheme)
	_ = gatewayv1.Install(scheme)
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		fmt.Println("KUBEBUILDER_ASSETS is not set, only unit tests run; run make test")
		os.Exit(m.Run())
	}
	haveServers = true
	hostEnv := &envtest.Environment{}
	virtualEnv = &envtest.Environment{}
	for _, resource := range []string{"httproutes", "referencegrants", "gatewayclasses"} {
		path, err := testenv.GatewayCRD(resource)
		if err != nil {
			panic(err)
		}
		hostEnv.CRDDirectoryPaths = append(hostEnv.CRDDirectoryPaths, path)
	}
	dir, err := os.MkdirTemp("", "syncer")
	if err != nil {
		panic(err)
	}
	defer os.RemoveAll(dir)
	serverDir = dir
	if err := writeFiles(dir); err != nil {
		panic(err)
	}
	virtualEnv.ControlPlane.GetAPIServer().Configure().Set("admission-control-config-file", filepath.Join(dir, "admission.yaml")).
		Set("audit-policy-file", filepath.Join(dir, "audit.yaml")).Set("audit-log-path", filepath.Join(dir, "audit.log"))
	if hostConfig, err = hostEnv.Start(); err != nil {
		panic(err)
	}
	if virtualConfig, err = virtualEnv.Start(); err != nil {
		panic(err)
	}
	hostAPI, virtualAPI = mustClient(hostConfig), mustClient(virtualConfig)
	if err := testenv.InstallChart(context.Background(), hostAPI, filepath.Join("..", "..")); err != nil {
		panic(err)
	}
	node := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: "host-1", Labels: map[string]string{corev1.LabelHostname: "host-1", "secret.example.com/rack": "7"}},
	}
	if err := hostAPI.Create(context.Background(), node); err != nil {
		panic(err)
	}
	for name, reclaim := range map[string]corev1.PersistentVolumeReclaimPolicy{"fast": corev1.PersistentVolumeReclaimDelete, "secret": corev1.PersistentVolumeReclaimRetain} {
		class := &storagev1.StorageClass{
			ObjectMeta: metav1.ObjectMeta{Name: name}, Provisioner: "disks.example.com", Parameters: map[string]string{"pool": "internal"},
			ReclaimPolicy: &reclaim, VolumeBindingMode: new(storagev1.VolumeBindingWaitForFirstConsumer), AllowVolumeExpansion: new(true),
		}
		if err := hostAPI.Create(context.Background(), class); err != nil {
			panic(err)
		}
	}
	code := m.Run()
	_ = errors.Join(hostEnv.Stop(), virtualEnv.Stop())
	os.Exit(code)
}

// asSyncer returns the user that the operator binds to cluster-admin for the syncer.
func asSyncer(config *rest.Config) *rest.Config {
	config = rest.CopyConfig(config)
	config.Impersonate = rest.ImpersonationConfig{UserName: controlplane.SyncerUser, Groups: []string{"system:masters"}}
	return config
}

// The tests of several worktrees can run on one machine, so the ports of the syncer are chosen at the start.
var webhookAddress, streamingAddress, keysAddress = freeAddress(20000), freeAddress(25000), freeAddress(15000)

// freeAddress returns a free port of the 5000 above first. They are below the range that the system gives to outgoing
// connections, which could take the port while no syncer runs.
func freeAddress(first int) string {
	for {
		address := fmt.Sprintf("127.0.0.1:%d", first+rand.IntN(5000))
		if l, err := net.Listen("tcp", address); err == nil {
			_ = l.Close()
			return address
		}
	}
}

// writeFiles writes what the operator would mount into the virtual API server and the syncer.
func writeFiles(dir string) error {
	vc := &v1beta1.VirtualCluster{ObjectMeta: metav1.ObjectMeta{Name: "a"}}
	now := time.Now()
	root, err := controlplane.NewPKI(now)
	if err != nil {
		return err
	}
	addresses := controlplane.Addresses{API: "127.0.0.1", DNS: "127.0.0.1", Syncer: "127.0.0.1"}
	server, err := controlplane.APIServerSecret(vc, controlplane.Settings{}, []string{"10.0.0.0/24"}, addresses, controlplane.Trust{}, root, nil, now)
	if err != nil {
		return err
	}
	files := map[string][]byte{}
	for key, data := range controlplane.AdmissionFiles(dir, webhookAddress, root["serving-ca.crt"], pki.KeyPair{Cert: server["webhook-client.crt"], Key: server["webhook-client.key"]}, true) {
		files[controlplane.AdmissionPaths()[key]] = data
	}
	syncer, err := controlplane.SyncerSecret(vc, addresses, controlplane.Trust{}, root, nil, now)
	if err != nil {
		return err
	}
	maps.Copy(files, syncer)
	developer, err := controlplane.DeveloperSecret(vc, controlplane.Settings{}, root, nil, now)
	if err != nil {
		return err
	}
	files["serving-ca.crt"] = root["serving-ca.crt"]
	files["clients/developer.crt"], files["clients/developer.key"] = developer["client.crt"], developer["client.key"]
	for _, name := range []string{"webhook-client", "streaming-client", "front-proxy-client"} {
		files["clients/"+name+".crt"], files["clients/"+name+".key"] = server[name+".crt"], server[name+".key"]
	}
	for name, data := range files {
		path := filepath.Join(dir, name)
		if err := errors.Join(os.MkdirAll(filepath.Dir(path), 0o700), os.WriteFile(path, data, 0o600)); err != nil {
			return err
		}
	}
	return nil
}

func mustClient(config *rest.Config) client.Client {
	c, err := client.New(config, client.Options{Scheme: scheme})
	if err != nil {
		panic(err)
	}
	return c
}

// world is one virtual cluster on the shared host.
type world struct {
	*testing.T
	Cluster
	namespace string
	host      client.Client
	virtual   client.Client
	stop      func()
	sweeper   *Sweeper

	mu    sync.Mutex
	verbs []string // host writes, such as "delete Pod grace=1"
	// budget is the number of writes, on both sides, until every further one fails. Negative means no limit.
	budget atomic.Int64
	// fault refuses single requests.
	fault atomic.Pointer[func(verb string, obj client.Object, host bool) error]
	// transport changes the answers of the virtual API server to the syncer.
	transport   func(http.RoundTripper) http.RoundTripper
	syncTimeout time.Duration
	// limit replaces the limit on what the syncer writes.
	limit *Budget
	// sent counts the requests that change the host, below every client.
	sent atomic.Int64
}

// internet is what a cluster without spec.egress gets.
func internet() []translate.Allowance {
	allowed, _ := controlplane.Egress(&v1beta1.VirtualCluster{}, controlplane.Settings{}, nil)
	return allowed
}

// forgetDatabase deletes the record of the database, so that the syncer finds one that it does not know.
func (w *world) forgetDatabase() {
	w.Helper()
	record := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: "kube-system", Name: storeName}}
	w.must(client.IgnoreNotFound(mustClient(asSyncer(virtualConfig)).Delete(w.Context(), record)))
}

func newWorld(t *testing.T) *world {
	if !haveServers {
		t.Skip("needs API servers")
	}
	n := clusters.Add(1)
	w := &world{T: t, limit: NewBudget(), host: hostAPI, virtual: virtualAPI, namespace: fmt.Sprintf("shop-%d", n), stop: func() {}}
	w.budget.Store(-1)
	w.Cluster = Cluster{Name: fmt.Sprintf("w%d", n), UID: fmt.Sprintf("00000000-0000-0000-0000-%012d", n), APIAddress: "198.51.100.1", DNSAddress: "198.51.100.2", Domain: "cluster.local",
		NodeAddress: "127.0.0.1", StorageClasses: []string{"fast", "absent"}, DefaultStorageClass: "fast", Egress: internet()}
	vc := &v1beta1.VirtualCluster{ObjectMeta: metav1.ObjectMeta{Name: w.Name, UID: types.UID(w.UID)}}
	vc.Spec.Isolation.PodSecurity = "baseline"
	vc.Spec.Budget = v1beta1.Budget{CPU: resource.MustParse("100"), Memory: resource.MustParse("100Gi"), Storage: resource.MustParse("10Gi"), EphemeralStorage: resource.MustParse("200Gi"), Pods: 100}
	var objects []client.Object
	for _, ns := range controlplane.Namespaces(vc, controlplane.Settings{}, w.Egress) {
		objects = append(objects, ns)
	}
	objects = append(objects, controlplane.Quota(vc), controlplane.Limits(vc), controlplane.WorkloadServiceAccount(vc),
		controlplane.SyncerServiceAccount(vc), controlplane.SyncerLease(vc), controlplane.SyncerState(vc))
	for _, b := range controlplane.SyncerBindings(vc) {
		objects = append(objects, b)
	}
	for _, p := range controlplane.NetworkPolicies(vc, controlplane.Settings{}, w.Egress) {
		if p.Name == names.EgressPolicy {
			objects = append(objects, p)
		}
	}
	clusterBinding := controlplane.SyncerClusterBinding(vc)
	clusterBinding.OwnerReferences = nil
	objects = append(objects, clusterBinding)
	for _, obj := range objects {
		w.must(hostAPI.Create(t.Context(), obj))
	}
	// The quota controller does not run here. Without a status the quota does not limit anything.
	quota := controlplane.Quota(vc)
	w.must(hostAPI.Get(t.Context(), client.ObjectKeyFromObject(quota), quota))
	quota.Status.Hard = quota.Spec.Hard
	quota.Status.Used = corev1.ResourceList{}
	for name := range quota.Spec.Hard {
		quota.Status.Used[name] = resource.MustParse("0")
	}
	w.must(hostAPI.Status().Update(t.Context(), quota))

	// All worlds share one virtual API server. Each starts with an unknown database.
	w.forgetDatabase()
	w.must(virtualAPI.Create(t.Context(), &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: w.namespace}}))
	w.must(virtualAPI.Create(t.Context(), &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Namespace: w.namespace, Name: "default"}}))
	t.Cleanup(func() {
		w.stop()
		// Other worlds must not find these objects.
		syncer := mustClient(asSyncer(virtualConfig))
		pods := &corev1.PodList{}
		services := &corev1.ServiceList{}
		_ = virtualAPI.List(context.Background(), services, client.InNamespace(w.namespace))
		for _, s := range services.Items {
			s.Finalizers = nil
			_ = syncer.Update(context.Background(), &s)
			_ = virtualAPI.Delete(context.Background(), &s)
		}
		// Both servers give out addresses of one small range. A Service that stays takes an address from later tests.
		_ = hostAPI.List(context.Background(), services, client.InNamespace(w.workload()))
		for _, s := range services.Items {
			_ = hostAPI.Delete(context.Background(), &s)
		}
		claims := &corev1.PersistentVolumeClaimList{}
		_ = virtualAPI.List(context.Background(), claims, client.InNamespace(w.namespace))
		for _, c := range claims.Items {
			c.Finalizers = nil
			_ = syncer.Update(context.Background(), &c)
			_ = virtualAPI.Delete(context.Background(), &c)
		}
		_ = virtualAPI.List(context.Background(), pods, client.InNamespace(w.namespace))
		for _, p := range pods.Items {
			p.Finalizers = nil
			_ = syncer.Update(context.Background(), &p)
			_ = virtualAPI.Delete(context.Background(), &p, client.GracePeriodSeconds(0))
		}
	})
	return w
}

func (w *world) must(err error) {
	w.Helper()
	if err != nil {
		w.Fatal(err)
	}
}

// start runs a syncer process with its real host rights.
func (w *world) start() {
	w.Helper()
	paid := writes(w)
	ctx, cancel := context.WithCancel(context.Background())
	host, err := cluster.New(w.hostConfig(), func(o *cluster.Options) {
		o.Scheme = scheme
		o.Cache = HostCache(w.Cluster)
	})
	w.must(err)
	virtual := asSyncer(virtualConfig)
	if w.transport != nil {
		virtual.Wrap(w.transport)
	}
	mgr, err := ctrl.NewManager(virtual, ctrl.Options{
		Scheme: scheme, Metrics: metricsserver.Options{BindAddress: "0"}, HealthProbeBindAddress: "0",
		Controller: config.Controller{SkipNameValidation: new(true), CacheSyncTimeout: w.syncTimeout},
	})
	w.must(err)
	w.sweeper, err = Setup(mgr, host, w.Cluster, Servers{Dir: serverDir, WebhookAddress: webhookAddress, StreamingAddress: streamingAddress, KeysAddress: keysAddress}, w.limit, func(h, v Side) (Side, Side) {
		return Side{Client: w.wrap(h.Client, true), Live: h.Live}, Side{Client: w.wrap(v.Client, false), Live: v.Live}
	})
	w.must(err)
	trimmed := w.trim(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		if err := mgr.Start(ctx); err != nil {
			fmt.Println("manager:", err)
		}
	}()
	w.stop = func() {
		cancel()
		<-done
		<-trimmed
		w.stop = func() {}
		if sent, paid := w.sent.Swap(0), writes(w)-paid; sent > paid {
			w.Errorf("the syncer changed the host with %d requests and paid for %d", sent, paid)
		}
	}
}

// hostConfig is the user of the syncer on the host, and counts what it changes there.
func (w *world) hostConfig() *rest.Config {
	config := testenv.As(hostConfig, names.SystemNamespace(w.Name), names.ComponentSyncer)
	config.Wrap(func(next http.RoundTripper) http.RoundTripper {
		return roundTripper(func(r *http.Request) (*http.Response, error) {
			answer, err := next.RoundTrip(r)
			stream := strings.HasSuffix(r.URL.Path, "/exec") || strings.HasSuffix(r.URL.Path, "/attach") || strings.HasSuffix(r.URL.Path, "/portforward")
			if err == nil && r.Method != http.MethodGet && !stream && answer.StatusCode < 300 {
				w.sent.Add(1)
			}
			return answer, err
		})
	})
	return config
}

// writes returns how many writes to the host were paid for.
func writes(w *world) int64 {
	w.Helper()
	families, err := metrics.Registry.Gather()
	w.must(err)
	var count uint64
	for _, family := range families {
		if family.GetName() == "fastcluster_syncer_host_write_bytes" {
			for _, m := range family.Metric {
				count += m.Histogram.GetSampleCount()
			}
		}
	}
	return int64(count)
}

// trim runs the part of the syncer that starts before the virtual API server answers.
func (w *world) trim(ctx context.Context) (done chan struct{}) {
	w.Helper()
	mgr, err := NewTrimmer(w.hostConfig(), scheme, w.Cluster, w.limit)
	w.must(err)
	done = make(chan struct{})
	go func() {
		defer close(done)
		if err := mgr.Start(ctx); err != nil {
			fmt.Println("trimmer:", err)
		}
	}()
	return done
}

// wrap records host writes and simulates a crash after a number of writes.
func (w *world) wrap(c client.Client, host bool) client.Client {
	write := func(verb string, obj client.Object, detail string) error {
		if w.budget.Load() == 0 {
			return errCrash
		}
		w.budget.Add(-1)
		if fault := w.fault.Load(); fault != nil {
			if err := (*fault)(verb+detail, obj, host); err != nil {
				return err
			}
		}
		if host {
			w.mu.Lock()
			w.verbs = append(w.verbs, fmt.Sprintf("%s %T%s", verb, obj, detail))
			w.mu.Unlock()
		}
		return nil
	}
	return interceptor.NewClient(watchless{c}, interceptor.Funcs{
		Create: func(ctx context.Context, c client.WithWatch, o client.Object, opts ...client.CreateOption) error {
			if err := write("create", o, ""); err != nil {
				return err
			}
			return c.Create(ctx, o, opts...)
		},
		Update: func(ctx context.Context, c client.WithWatch, o client.Object, opts ...client.UpdateOption) error {
			if err := write("update", o, ""); err != nil {
				return err
			}
			return c.Update(ctx, o, opts...)
		},
		Patch: func(ctx context.Context, c client.WithWatch, o client.Object, p client.Patch, opts ...client.PatchOption) error {
			if err := write("patch", o, ""); err != nil {
				return err
			}
			return c.Patch(ctx, o, p, opts...)
		},
		Delete: func(ctx context.Context, c client.WithWatch, o client.Object, opts ...client.DeleteOption) error {
			options := (&client.DeleteOptions{}).ApplyOptions(opts)
			detail := " no grace"
			if options.GracePeriodSeconds != nil {
				detail = fmt.Sprintf(" grace=%d", *options.GracePeriodSeconds)
			}
			if err := write("delete", o, detail); err != nil {
				return err
			}
			return c.Delete(ctx, o, opts...)
		},
		SubResourcePatch: func(ctx context.Context, c client.Client, sub string, o client.Object, p client.Patch, opts ...client.SubResourcePatchOption) error {
			if err := write("patch", o, " "+sub); err != nil {
				return err
			}
			return c.SubResource(sub).Patch(ctx, o, p, opts...)
		},
		SubResourceCreate: func(ctx context.Context, c client.Client, sub string, o, s client.Object, opts ...client.SubResourceCreateOption) error {
			if err := write("create", o, ""); err != nil {
				return err
			}
			return c.SubResource(sub).Create(ctx, o, s, opts...)
		},
	})
}

func (w *world) hostWrites(prefix string) []string {
	w.mu.Lock()
	defer w.mu.Unlock()
	var out []string
	for _, v := range w.verbs {
		if strings.HasPrefix(v, prefix) {
			out = append(out, v)
		}
	}
	return out
}

func (w *world) eventually(what string, check func() bool) {
	w.Helper()
	w.within(20*time.Second, what, check)
}

func (w *world) within(limit time.Duration, what string, check func() bool) {
	w.Helper()
	deadline := time.Now().Add(limit)
	for time.Now().Before(deadline) {
		if w.budget.Load() == 0 {
			// The process has died and the host starts it again.
			w.stop()
			w.budget.Store(-1)
			w.start()
		}
		if check() {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	pods := &corev1.PodList{}
	_ = w.virtual.List(context.Background(), pods, client.InNamespace(w.namespace))
	for _, p := range pods.Items {
		w.Logf("virtual %s: node %q, deletion %v, finalizers %v, status %+v", p.Name, p.Spec.NodeName, p.DeletionTimestamp, p.Finalizers, p.Status)
	}
	w.Fatalf("timeout: %s", what)
}

func (w *world) pod(name string, change func(*corev1.Pod)) *corev1.Pod {
	w.Helper()
	p := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Namespace: w.namespace, Name: name, Labels: map[string]string{"app": "web"}},
		Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "main", Image: "example.com/web"}}, TerminationGracePeriodSeconds: new(int64(5))},
	}
	if change != nil {
		change(p)
	}
	w.must(w.virtual.Create(w.Context(), p))
	return p
}

func (w *world) virtualPod(name string) *corev1.Pod {
	p := &corev1.Pod{}
	if w.virtual.Get(context.Background(), client.ObjectKey{Namespace: w.namespace, Name: name}, p) != nil {
		return nil
	}
	return p
}

func (w *world) hostPod(name string) *corev1.Pod {
	p := &corev1.Pod{}
	if w.host.Get(context.Background(), client.ObjectKey{Namespace: w.workload(), Name: translate.HostName(w.namespace, name)}, p) != nil {
		return nil
	}
	return p
}

// run plays the host scheduler and the kubelet until the virtual Pod is Running.
func (w *world) run(name string) *corev1.Pod {
	w.Helper()
	w.eventually("host Pod of "+name, func() bool { return w.hostPod(name) != nil })
	w.kubeletRun(name)
	w.eventually(name+" is Running", func() bool {
		p := w.virtualPod(name)
		return p != nil && p.Status.Phase == corev1.PodRunning && p.Spec.NodeName == "host-1"
	})
	return w.virtualPod(name)
}

func (w *world) kubeletRun(name string) {
	w.Helper()
	host := w.hostPod(name)
	if host.Spec.NodeName == "" {
		w.must(w.host.SubResource("binding").Create(context.Background(), host, &corev1.Binding{Target: corev1.ObjectReference{Kind: "Node", Name: "host-1"}}))
	}
	host = w.hostPod(name)
	host.Status.Phase = corev1.PodRunning
	host.Status.QOSClass = corev1.PodQOSBurstable
	host.Status.PodIP, host.Status.PodIPs = "198.51.100.77", []corev1.PodIP{{IP: "198.51.100.77"}}
	host.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}, {Type: corev1.PodScheduled, Status: corev1.ConditionTrue}}
	host.Status.ContainerStatuses = []corev1.ContainerStatus{{Name: "main", Ready: true, State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}}}
	w.must(w.host.Status().Update(context.Background(), host))
}

// kubeletStop confirms that a terminating host Pod has stopped.
func (w *world) kubeletStop(name string) {
	w.Helper()
	w.eventually("host Pod of "+name+" is terminating", func() bool {
		p := w.hostPod(name)
		return p == nil || !p.DeletionTimestamp.IsZero()
	})
	if p := w.hostPod(name); p != nil {
		w.must(client.IgnoreNotFound(w.host.Delete(context.Background(), p, client.GracePeriodSeconds(0))))
	}
}

func (w *world) gone(name string) {
	w.Helper()
	w.eventually(name+" is gone", func() bool { return w.virtualPod(name) == nil })
	if w.hostPod(name) != nil {
		w.Errorf("%s: the virtual Pod is gone before the host Pod", name)
	}
	for _, d := range w.hostWrites("delete") {
		if strings.HasSuffix(d, "grace=0") || strings.HasSuffix(d, "no grace") {
			w.Errorf("host delete without a grace period: %s", d)
		}
	}
}

func condition(p *corev1.Pod, kind corev1.PodConditionType) corev1.PodCondition {
	for _, c := range p.Status.Conditions {
		if c.Type == kind {
			return c
		}
	}
	return corev1.PodCondition{}
}

func TestPodLifecycle(t *testing.T) {
	w := newWorld(t)
	w.must(w.virtual.Create(t.Context(), &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: w.namespace, Name: "db"}, Data: map[string][]byte{"k": []byte("1")}}))
	w.start()
	created := w.pod("web", func(p *corev1.Pod) {
		p.Spec.Tolerations = []corev1.Toleration{{Operator: corev1.TolerationOpExists}}
		p.Spec.Containers[0].EnvFrom = []corev1.EnvFromSource{
			{SecretRef: &corev1.SecretEnvSource{LocalObjectReference: corev1.LocalObjectReference{Name: "db"}}},
			{ConfigMapRef: &corev1.ConfigMapEnvSource{LocalObjectReference: corev1.LocalObjectReference{Name: "late"}}},
		}
		p.Spec.ServiceAccountName = "default"
		p.Spec.Volumes = []corev1.Volume{{Name: "token", VolumeSource: corev1.VolumeSource{Projected: &corev1.ProjectedVolumeSource{
			Sources: []corev1.VolumeProjection{{ServiceAccountToken: &corev1.ServiceAccountTokenProjection{Path: "token", ExpirationSeconds: new(int64(3607))}}},
		}}}}
	})
	running := w.run("web")
	host := w.hostPod("web")

	if !slices.Contains(running.Finalizers, Finalizer) {
		t.Error("no finalizer")
	}
	if running.Status.QOSClass != created.Status.QOSClass || running.Status.PodIP != "198.51.100.77" || condition(running, corev1.PodReady).Status != corev1.ConditionTrue {
		t.Errorf("status %+v", running.Status)
	}
	if c := condition(running, ConditionFieldsIgnored); c.Status != corev1.ConditionTrue || c.Message != "spec.tolerations[0]" {
		t.Errorf("ignored fields: %+v", c)
	}
	namespaces := &corev1.NamespaceList{}
	w.must(w.host.List(t.Context(), namespaces))
	if slices.ContainsFunc(namespaces.Items, func(n corev1.Namespace) bool { return n.Name == w.namespace }) {
		t.Error("the virtual namespace exists on the host")
	}

	token := &corev1.Secret{}
	w.must(w.host.Get(t.Context(), client.ObjectKey{Namespace: w.workload(), Name: translate.TokenSecretName(host.Name)}, token))
	if len(token.Data["token.0"]) == 0 || len(token.OwnerReferences) != 1 || token.OwnerReferences[0].UID != host.UID {
		t.Errorf("token Secret: keys %d, owners %+v", len(token.Data), token.OwnerReferences)
	}

	copied := func(obj client.Object, name string) bool {
		return w.host.Get(context.Background(), client.ObjectKey{Namespace: w.workload(), Name: translate.HostName(w.namespace, name)}, obj) == nil
	}
	secret, config := &corev1.Secret{}, &corev1.ConfigMap{}
	if !copied(secret, "db") || string(secret.Data["k"]) != "1" {
		t.Error("the Secret is not on the host")
	}
	if copied(config, "late") {
		t.Error("a missing ConfigMap appeared")
	}
	w.must(w.virtual.Create(t.Context(), &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: w.namespace, Name: "late"}, Data: map[string]string{"a": "b"}}))
	w.eventually("the late ConfigMap is copied", func() bool { return copied(config, "late") })
	w.must(w.virtual.Patch(t.Context(), &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: w.namespace, Name: "db"}}, client.RawPatch("application/merge-patch+json", []byte(`{"data":{"k":"Mg=="}}`))))
	w.eventually("the Secret is updated", func() bool { return copied(secret, "db") && string(secret.Data["k"]) == "2" })

	w.must(w.virtual.Delete(t.Context(), running))
	w.eventually("the host Pod is terminating", func() bool { p := w.hostPod("web"); return p != nil && !p.DeletionTimestamp.IsZero() })
	if w.virtualPod("web") == nil {
		t.Error("the name is free before the host has stopped the Pod")
	}
	w.kubeletStop("web")
	w.gone("web")
	if d := w.hostWrites("delete"); !slices.Equal(d, []string{"delete *v1.Pod grace=5"}) {
		t.Errorf("host deletes %v", d)
	}
}

// TestLongDeleteIsShortened: the request to delete can ask for more time than the spec.
func TestLongDeleteIsShortened(t *testing.T) {
	w := newWorld(t)
	w.start()
	w.pod("web", nil)
	p := w.run("web")
	w.must(w.virtual.Delete(t.Context(), p, client.GracePeriodSeconds(86400)))
	w.eventually("the host Pod is terminating", func() bool { h := w.hostPod("web"); return h != nil && !h.DeletionTimestamp.IsZero() })
	if got := *w.hostPod("web").DeletionGracePeriodSeconds; got != translate.MaxGracePeriod {
		t.Errorf("the host Pod has %d seconds", got)
	}
	w.kubeletStop("web")
	w.gone("web")
}

func TestForcedDeleteWaitsForTheHost(t *testing.T) {
	w := newWorld(t)
	w.start()
	w.pod("web", nil)
	p := w.run("web")
	w.must(w.virtual.Delete(t.Context(), p, client.GracePeriodSeconds(0)))
	w.eventually("the host Pod is terminating", func() bool { h := w.hostPod("web"); return h != nil && !h.DeletionTimestamp.IsZero() })
	time.Sleep(300 * time.Millisecond)
	if w.virtualPod("web") == nil {
		t.Error("the name is free before the host has stopped the Pod")
	}
	w.kubeletStop("web")
	w.gone("web")
}

func TestRefusals(t *testing.T) {
	w := newWorld(t)
	w.start()
	for name, c := range map[string]struct {
		change          func(*corev1.Pod)
		reason, message string
	}{
		"host-network": {func(p *corev1.Pod) { p.Spec.HostNetwork = true }, reasonRejected, "spec.hostNetwork"},
		"too-large": {func(p *corev1.Pod) {
			p.Spec.Containers[0].Resources.Requests = corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("900")}
		}, reasonBudget, "exceeded quota: budget"},
	} {
		w.pod(name, c.change)
		w.eventually(name+" is refused", func() bool {
			got := condition(w.virtualPod(name), corev1.PodScheduled)
			return got.Status == corev1.ConditionFalse && got.Reason == c.reason && strings.Contains(got.Message, c.message)
		})
		if w.hostPod(name) != nil {
			t.Errorf("%s runs on the host", name)
		}
		w.must(w.virtual.Delete(t.Context(), w.virtualPod(name)))
		w.gone(name)
	}
}

func TestHostSideLoss(t *testing.T) {
	w := newWorld(t)
	w.start()
	controller := []metav1.OwnerReference{{APIVersion: "apps/v1", Kind: "ReplicaSet", Name: "rs", UID: "11111111-1111-1111-1111-111111111111", Controller: new(true)}}

	w.pod("drained", func(p *corev1.Pod) { p.OwnerReferences = controller })
	w.run("drained")
	w.must(w.host.Delete(t.Context(), w.hostPod("drained")))
	w.eventually("the virtual Pod is deleted with its host Pod", func() bool { p := w.virtualPod("drained"); return p != nil && !p.DeletionTimestamp.IsZero() })
	w.kubeletStop("drained")
	w.gone("drained")

	w.pod("bare", nil)
	w.run("bare")
	// A forced delete first sets deletionTimestamp. A running syncer may see that and treat it as a drain.
	w.stop()
	w.must(w.host.Delete(t.Context(), w.hostPod("bare"), client.GracePeriodSeconds(0)))
	w.start()
	w.eventually("a lost Pod without a controller stays visible as Failed", func() bool {
		p := w.virtualPod("bare")
		return p != nil && p.Status.Phase == corev1.PodFailed && p.Status.Reason == reasonHostLost
	})
	time.Sleep(500 * time.Millisecond)
	if w.hostPod("bare") != nil {
		t.Error("a bound Pod was created again")
	}

	w.pod("owned", func(p *corev1.Pod) { p.OwnerReferences = controller })
	w.run("owned")
	w.must(w.host.Delete(t.Context(), w.hostPod("owned"), client.GracePeriodSeconds(0)))
	w.gone("owned")

	w.pod("evicted", nil)
	w.run("evicted")
	h := w.hostPod("evicted")
	h.Status.Phase, h.Status.Reason = corev1.PodFailed, "Evicted"
	w.must(w.host.Status().Update(t.Context(), h))
	w.eventually("an evicted Pod shows its status", func() bool { return w.virtualPod("evicted").Status.Reason == "Evicted" })
	if p := w.virtualPod("evicted"); !p.DeletionTimestamp.IsZero() {
		t.Error("an evicted Pod was deleted")
	}
}

func TestWorkWhileTheSyncerIsDown(t *testing.T) {
	w := newWorld(t)
	w.start()
	const count = 20
	for i := range count {
		w.pod(fmt.Sprintf("web-%d", i), nil)
	}
	for i := range count {
		w.run(fmt.Sprintf("web-%d", i))
	}
	w.stop()
	w.must(w.virtual.Delete(t.Context(), &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: w.namespace}}))
	for i := range count { // The namespace controller does not run here.
		w.must(w.virtual.Delete(t.Context(), w.virtualPod(fmt.Sprintf("web-%d", i))))
	}
	w.start()
	for i := range count {
		w.kubeletStop(fmt.Sprintf("web-%d", i))
	}
	for i := range count {
		w.gone(fmt.Sprintf("web-%d", i))
	}
}

func TestAbsentVirtualPodIsNeverAReasonToDelete(t *testing.T) {
	w := newWorld(t)
	w.start()
	w.pod("web", nil)
	w.run("web")
	w.stop()
	p := w.virtualPod("web")
	p.Finalizers = nil
	w.must(w.virtual.Update(t.Context(), p))
	w.must(w.virtual.Delete(t.Context(), p, client.GracePeriodSeconds(0)))
	w.eventually("the virtual Pod is lost", func() bool { return w.virtualPod("web") == nil })
	w.start()
	time.Sleep(2 * time.Second)
	if h := w.hostPod("web"); h == nil || !h.DeletionTimestamp.IsZero() {
		t.Error("the host Pod was deleted")
	}
	if d := w.hostWrites("delete"); len(d) > 0 {
		t.Errorf("host deletes %v", d)
	}
}

func TestUnknownDatabaseStopsAllHostWrites(t *testing.T) {
	w := newWorld(t)
	w.start()
	w.pod("web", nil)
	w.run("web")
	w.pod("kept", nil)
	w.run("kept")
	w.stop()
	w.forgetDatabase()
	w.must(w.virtual.Delete(t.Context(), w.virtualPod("web")))
	w.pod("other", nil)
	kept := w.hostPod("kept")
	kept.Status.Message = "seen during the pause"
	w.must(w.host.Status().Update(t.Context(), kept))
	w.mu.Lock()
	w.verbs = nil
	w.mu.Unlock()
	w.start()
	time.Sleep(3 * time.Second)
	if h := w.hostPod("web"); h == nil || !h.DeletionTimestamp.IsZero() {
		t.Error("the host Pod was deleted")
	}
	if got := w.virtualPod("kept").Status.Message; got != "seen during the pause" {
		t.Errorf("the status of a matching Pod is not copied: %q", got)
	}
	for _, v := range w.hostWrites("") {
		if v != "update *v1.ConfigMap" {
			t.Errorf("host write during a pause: %s", v)
		}
	}
	state := &corev1.ConfigMap{}
	w.must(w.host.Get(t.Context(), client.ObjectKey{Namespace: names.SystemNamespace(w.Name), Name: names.StateConfigMap}, state))
	if state.Data[keyPaused] == "" {
		t.Error("the pause is not recorded")
	}
}

// TestCrashAfterEveryWrite creates and deletes a Pod while the process dies after the n-th write, for every n.
func TestCrashAfterEveryWrite(t *testing.T) {
	w := newWorld(t)
	w.start()
	w.pod("first", nil)
	w.run("first")
	finished := false
	for n := int64(0); !finished; n++ {
		if n > 40 {
			t.Fatal("the scenario never ends")
		}
		name := fmt.Sprintf("crash-%d", n)
		w.stop()
		w.budget.Store(n)
		w.start()
		w.pod(name, func(p *corev1.Pod) {
			p.Spec.ServiceAccountName = "default"
			p.Spec.Volumes = []corev1.Volume{{Name: "token", VolumeSource: corev1.VolumeSource{Projected: &corev1.ProjectedVolumeSource{
				Sources: []corev1.VolumeProjection{{ServiceAccountToken: &corev1.ServiceAccountTokenProjection{Path: "token"}}},
			}}}}
		})
		w.run(name)
		finished = w.budget.Load() > 0
		uid := w.hostPod(name).UID

		w.stop()
		w.budget.Store(n)
		w.start()
		w.must(w.virtual.Delete(t.Context(), w.virtualPod(name)))
		w.eventually("the host Pod is terminating", func() bool {
			h := w.hostPod(name)
			if h == nil || h.UID != uid {
				t.Fatalf("write %d: the host Pod was replaced", n)
			}
			return !h.DeletionTimestamp.IsZero()
		})
		w.kubeletStop(name)
		w.gone(name)
		finished = finished && w.budget.Load() > 0
	}
	if h := w.hostPod("first"); h == nil || !h.DeletionTimestamp.IsZero() {
		t.Error("an unrelated Pod was touched")
	}
}

func TestDeadWebhookOfTheDeveloperDoesNotStopPods(t *testing.T) {
	w := newWorld(t)
	hook := &admissionv1.ValidatingWebhookConfiguration{
		ObjectMeta: metav1.ObjectMeta{Name: "dead"},
		Webhooks: []admissionv1.ValidatingWebhook{{
			Name: "dead.example.com", AdmissionReviewVersions: []string{"v1"}, SideEffects: new(admissionv1.SideEffectClassNone),
			FailurePolicy: new(admissionv1.Fail), TimeoutSeconds: new(int32(1)),
			ClientConfig: admissionv1.WebhookClientConfig{URL: new("https://127.0.0.1:1/")},
			Rules: []admissionv1.RuleWithOperations{{
				Operations: []admissionv1.OperationType{admissionv1.Update},
				Rule:       admissionv1.Rule{APIGroups: []string{""}, APIVersions: []string{"v1"}, Resources: []string{"pods"}},
			}},
		}},
	}
	w.must(w.virtual.Create(t.Context(), hook))
	defer func() { _ = w.virtual.Delete(context.Background(), hook) }()
	time.Sleep(time.Second)
	w.start()
	w.pod("web", nil)
	w.run("web")
	w.must(w.virtual.Delete(t.Context(), w.virtualPod("web")))
	w.kubeletStop("web")
	w.gone("web")
}

func TestNodes(t *testing.T) {
	w := newWorld(t)
	w.start()
	node := &corev1.Node{}
	w.eventually("the node is visible", func() bool { return w.virtual.Get(context.Background(), client.ObjectKey{Name: "host-1"}, node) == nil })
	if _, ok := node.Labels["secret.example.com/rack"]; ok || node.Labels[corev1.LabelHostname] != "host-1" {
		t.Errorf("labels %v", node.Labels)
	}
	cordon := func(on bool) {
		h := &corev1.Node{}
		w.must(w.host.Get(t.Context(), client.ObjectKey{Name: "host-1"}, h))
		h.Spec.Unschedulable = on
		w.must(w.host.Update(t.Context(), h))
	}
	cordon(true)
	defer cordon(false)
	w.eventually("a cordon is visible", func() bool {
		return w.virtual.Get(context.Background(), client.ObjectKey{Name: "host-1"}, node) == nil && node.Spec.Unschedulable
	})
	if a := node.Status.Addresses; len(a) != 1 || a[0].Address != "127.0.0.1" || node.Status.DaemonEndpoints.KubeletEndpoint.Port != controlplane.StreamingPort {
		t.Errorf("kubelet address %+v %+v", a, node.Status.DaemonEndpoints)
	}

	// A node that no longer qualifies stays as long as a Pod runs there, and so does one that is gone.
	second := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "host-2"}}
	w.must(w.host.Create(t.Context(), second))
	defer func() { _ = w.host.Delete(context.Background(), second) }()
	second.Status.Conditions = []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionTrue}}
	w.must(w.host.Status().Update(t.Context(), second))
	seen := func() *corev1.Node {
		n := &corev1.Node{}
		if w.virtual.Get(context.Background(), client.ObjectKey{Name: "host-2"}, n) != nil {
			return nil
		}
		return n
	}
	w.eventually("the second node is visible", func() bool { return seen() != nil })
	w.pod("there", nil)
	w.eventually("the Pod is on the host", func() bool { return w.hostPod("there") != nil })
	w.must(w.host.SubResource("binding").Create(t.Context(), w.hostPod("there"), &corev1.Binding{Target: corev1.ObjectReference{Kind: "Node", Name: "host-2"}}))
	w.eventually("the Pod is bound", func() bool { return w.virtualPod("there").Spec.NodeName == "host-2" })
	w.must(w.host.Delete(t.Context(), second))
	w.eventually("the node is unknown", func() bool {
		n := seen()
		return n != nil && len(n.Status.Conditions) == 1 && n.Status.Conditions[0].Status == corev1.ConditionUnknown
	})
	w.must(w.virtual.Delete(t.Context(), w.virtualPod("there")))
	w.kubeletStop("there")
	w.gone("there")
	w.stop()
	w.start() // Instead of a minute until the next look.
	w.eventually("the node is removed", func() bool { return seen() == nil })
}

func TestNodeSelector(t *testing.T) {
	w := newWorld(t)
	other := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "host-3", Labels: map[string]string{"secret.example.com/rack": "8"}}}
	w.must(w.host.Create(t.Context(), other))
	defer func() { _ = w.host.Delete(context.Background(), other) }()
	w.NodeSelector = map[string]string{"secret.example.com/rack": "8"}
	w.start()
	w.eventually("only the selected node is visible", func() bool {
		return w.virtual.Get(context.Background(), client.ObjectKey{Name: "host-3"}, &corev1.Node{}) == nil &&
			w.virtual.Get(context.Background(), client.ObjectKey{Name: "host-1"}, &corev1.Node{}) != nil
	})
	w.pod("web", func(p *corev1.Pod) { p.Spec.NodeSelector = map[string]string{corev1.LabelOSStable: "linux"} })
	w.eventually("the host Pod has both selectors", func() bool { return w.hostPod("web") != nil })
	if s := w.hostPod("web").Spec.NodeSelector; s["secret.example.com/rack"] != "8" || s[corev1.LabelOSStable] != "linux" {
		t.Errorf("nodeSelector %v", s)
	}
}

// watchless lets the interceptor wrap a client that cannot watch.
type watchless struct{ client.Client }

func (watchless) Watch(context.Context, client.ObjectList, ...client.ListOption) (watch.Interface, error) {
	return nil, errors.New("not supported")
}

// TestHostAcceptsWhatTheTranslatorAccepts runs the variants through Pod Security, the budget and the host policies.
func TestHostAcceptsWhatTheTranslatorAccepts(t *testing.T) {
	w := newWorld(t)
	w.start()
	volume := func(source corev1.VolumeSource) func(*corev1.Pod) {
		return func(p *corev1.Pod) {
			p.Spec.Volumes = []corev1.Volume{{Name: "v", VolumeSource: source}}
			p.Spec.Containers[0].VolumeMounts = []corev1.VolumeMount{{Name: "v", MountPath: "/v"}}
		}
	}
	variants := map[string]func(*corev1.Pod){
		"plain":     nil,
		"empty-dir": volume(corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{Medium: corev1.StorageMediumMemory}}),
		"secret":    volume(corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{SecretName: "s", Optional: new(true)}}),
		"config":    volume(corev1.VolumeSource{ConfigMap: &corev1.ConfigMapVolumeSource{LocalObjectReference: corev1.LocalObjectReference{Name: "c"}}}),
		"claim":     volume(corev1.VolumeSource{PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: "d"}}),
		"downward": volume(corev1.VolumeSource{DownwardAPI: &corev1.DownwardAPIVolumeSource{Items: []corev1.DownwardAPIVolumeFile{
			{Path: "labels", FieldRef: &corev1.ObjectFieldSelector{FieldPath: "metadata.labels"}},
		}}}),
		"image": volume(corev1.VolumeSource{Image: &corev1.ImageVolumeSource{Reference: "example.com/data"}}),
		"token": func(p *corev1.Pod) {
			p.Spec.ServiceAccountName = "default"
			volume(corev1.VolumeSource{Projected: &corev1.ProjectedVolumeSource{Sources: []corev1.VolumeProjection{
				{ServiceAccountToken: &corev1.ServiceAccountTokenProjection{Path: "token", Audience: "vault"}},
			}}})(p)
		},
		"sidecar": func(p *corev1.Pod) {
			p.Spec.InitContainers = []corev1.Container{{Name: "side", Image: "example.com/side", RestartPolicy: new(corev1.ContainerRestartPolicyAlways)}}
		},
		"zero-limit": func(p *corev1.Pod) {
			p.Spec.Containers[0].Resources.Limits = corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("0")}
		},
		"bind-port": func(p *corev1.Pod) {
			p.Spec.Containers[0].SecurityContext = &corev1.SecurityContext{Capabilities: &corev1.Capabilities{
				Drop: []corev1.Capability{"ALL"}, Add: []corev1.Capability{"NET_BIND_SERVICE"},
			}}
		},
		"tolerations": func(p *corev1.Pod) { p.Spec.Tolerations = []corev1.Toleration{{Operator: corev1.TolerationOpExists}} },
		"spread": func(p *corev1.Pod) {
			p.Spec.TopologySpreadConstraints = []corev1.TopologySpreadConstraint{{
				MaxSkew: 1, TopologyKey: corev1.LabelHostname, WhenUnsatisfiable: corev1.ScheduleAnyway,
				LabelSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": "web"}},
			}}
		},
	}
	for name, change := range variants {
		w.pod(name, change)
	}
	for name := range variants {
		w.eventually(name+" is on the host", func() bool { return w.hostPod(name) != nil })
	}
}

func asHostSyncer(w *world) *rest.Config {
	return testenv.As(hostConfig, names.SystemNamespace(w.Name), names.ComponentSyncer)
}
