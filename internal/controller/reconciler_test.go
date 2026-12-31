// Copyright The FastCluster Authors.
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/fake"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	"github.com/frans-hub-io/fastcluster/api/v1beta1"
	"github.com/frans-hub-io/fastcluster/internal/controlplane"
	"github.com/frans-hub-io/fastcluster/internal/names"
	"github.com/frans-hub-io/fastcluster/internal/pki"
	"github.com/frans-hub-io/fastcluster/internal/testenv"
)

// api is the administrator. The reconciler works through asOperator, which has exactly the rights of the chart.
var (
	api, asOperator client.WithWatch
	hostConfig      *rest.Config
)

const (
	operatorNamespace = testenv.OperatorNamespace
	operatorAccount   = testenv.OperatorAccount
)

func TestMain(m *testing.M) {
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		fmt.Println("KUBEBUILDER_ASSETS is not set, skipping envtest; run make test")
		os.Exit(0)
	}
	paths := []string{filepath.Join("..", "..", "charts", "fastcluster", "templates", "fastcluster.franshub.io_virtualclusters.yaml")}
	for _, resource := range []string{"tlsroutes", "httproutes"} {
		path, err := testenv.GatewayCRD(resource)
		if err != nil {
			panic(err)
		}
		paths = append(paths, path)
	}
	env := &envtest.Environment{
		CRDDirectoryPaths:     paths,
		ErrorIfCRDPathMissing: true,
	}
	// Every cluster of the tests takes addresses, and the default range has room for about 250.
	env.ControlPlane.GetAPIServer().Configure().Set("service-cluster-ip-range", "10.0.0.0/20")
	config, err := env.Start()
	if err != nil {
		panic(err)
	}
	hostConfig = config
	scheme := runtime.NewScheme()
	_ = clientgoscheme.AddToScheme(scheme)
	_ = v1beta1.AddToScheme(scheme)
	_ = gatewayv1.Install(scheme)
	api, err = client.NewWithWatch(config, client.Options{Scheme: scheme})
	if err != nil {
		panic(err)
	}
	if err := testenv.InstallChart(context.Background(), api, filepath.Join("..", "..")); err != nil {
		panic(err)
	}
	asOperator, err = client.NewWithWatch(testenv.As(config, operatorNamespace, operatorAccount), client.Options{Scheme: scheme})
	if err != nil {
		panic(err)
	}
	if err := policiesActive(); err != nil {
		panic(err)
	}
	code := m.Run()
	_ = env.Stop()
	os.Exit(code)
}

// policiesActive waits until the API server enforces the policies of the chart, which it loads after they are stored.
func policiesActive() error {
	return wait.PollUntilContextTimeout(context.Background(), 100*time.Millisecond, 30*time.Second, true, func(ctx context.Context) (bool, error) {
		probe := &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "probe"}}
		err := asOperator.Create(ctx, probe, client.DryRunAll)
		return err != nil && strings.Contains(err.Error(), "does not belong to a virtual cluster"), nil
	})
}

type harness struct {
	*Reconciler
	t       *testing.T
	writes  atomic.Int64
	virtual *fake.Clientset
	dynamic *dynamicfake.FakeDynamicClient
	events  *events.FakeRecorder
	now     time.Time
}

func newHarness(t *testing.T) *harness {
	h := &harness{t: t, virtual: fake.NewClientset(), dynamic: dynamicfake.NewSimpleDynamicClient(runtime.NewScheme()), events: events.NewFakeRecorder(100), now: time.Now()}
	count := func() { h.writes.Add(1) }
	counted := interceptor.NewClient(asOperator, interceptor.Funcs{
		Create: func(ctx context.Context, c client.WithWatch, o client.Object, opts ...client.CreateOption) error {
			count()
			return c.Create(ctx, o, opts...)
		},
		Update: func(ctx context.Context, c client.WithWatch, o client.Object, opts ...client.UpdateOption) error {
			count()
			return c.Update(ctx, o, opts...)
		},
		Patch: func(ctx context.Context, c client.WithWatch, o client.Object, p client.Patch, opts ...client.PatchOption) error {
			count()
			return c.Patch(ctx, o, p, opts...)
		},
		SubResourcePatch: func(ctx context.Context, c client.Client, sub string, o client.Object, p client.Patch, opts ...client.SubResourcePatchOption) error {
			count()
			return c.SubResource(sub).Patch(ctx, o, p, opts...)
		},
		Delete: func(ctx context.Context, c client.WithWatch, o client.Object, opts ...client.DeleteOption) error {
			count()
			return c.Delete(ctx, o, opts...)
		},
		DeleteAllOf: func(ctx context.Context, c client.WithWatch, o client.Object, opts ...client.DeleteAllOfOption) error {
			count()
			return c.DeleteAllOf(ctx, o, opts...)
		},
	})
	h.Reconciler = &Reconciler{
		Client: counted, APIReader: asOperator, ServiceAccount: operatorAccount,
		Settings:             controlplane.Settings{OperatorNamespace: operatorNamespace, HostAPIPorts: []int{443, 6443}},
		Images:               controlplane.Images{APIServer: "a", ControllerManager: "c", Kine: "k", Syncer: "s", DNS: "d", SyncerPullPolicy: corev1.PullAlways},
		VirtualClient:        func(*v1beta1.VirtualCluster, map[string][]byte) (kubernetes.Interface, error) { return h.virtual, nil },
		Now:                  func() time.Time { return h.now },
		MaxConcurrentUpdates: 5, Events: h.events,
		ServerNow: func(context.Context) (time.Time, error) { return h.now, nil },
	}
	h.VirtualDynamic = h.connectDynamic
	return h
}

func cluster(name string) *v1beta1.VirtualCluster {
	return &v1beta1.VirtualCluster{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec: v1beta1.VirtualClusterSpec{
			Owner: v1beta1.Owner{Kind: v1beta1.OwnerUser, Name: "dev@example.com"},
			Budget: v1beta1.Budget{
				CPU: resource.MustParse("10"), Memory: resource.MustParse("32Gi"), Storage: resource.MustParse("200Gi"), Pods: 100,
			},
		},
	}
}

func (h *harness) create(vc *v1beta1.VirtualCluster) *v1beta1.VirtualCluster {
	h.t.Helper()
	if err := api.Create(h.t.Context(), vc); err != nil {
		h.t.Fatal(err)
	}
	return vc
}

func (h *harness) reconcile(name string) error {
	_, err := h.Reconcile(h.t.Context(), ctrl.Request{NamespacedName: client.ObjectKey{Name: name}})
	return err
}

func (h *harness) mustReconcile(name string) *v1beta1.VirtualCluster {
	h.t.Helper()
	if err := h.reconcile(name); err != nil {
		h.t.Fatal(err)
	}
	vc := &v1beta1.VirtualCluster{}
	if err := api.Get(h.t.Context(), client.ObjectKey{Name: name}, vc); client.IgnoreNotFound(err) != nil {
		h.t.Fatal(err)
	}
	return vc
}

func (h *harness) get(obj client.Object, namespace, name string) {
	h.t.Helper()
	if err := api.Get(h.t.Context(), client.ObjectKey{Namespace: namespace, Name: name}, obj); err != nil {
		h.t.Fatal(err)
	}
}

// controlPlaneUp plays the part of the kubelet and the workload controllers, which envtest does not have.
func (h *harness) controlPlaneUp(name string) {
	h.t.Helper()
	ns := names.SystemNamespace(name)
	sts := &appsv1.StatefulSet{}
	h.get(sts, ns, names.ComponentAPIServer)
	n := *sts.Spec.Replicas
	sts.Status = appsv1.StatefulSetStatus{ObservedGeneration: sts.Generation, Replicas: n, ReadyReplicas: n, UpdatedReplicas: n, AvailableReplicas: n}
	objects := []client.Object{sts}
	for _, component := range []string{names.ComponentControllerManager, names.ComponentSyncer, names.ComponentDNS} {
		deploy := &appsv1.Deployment{}
		h.get(deploy, ns, component)
		n := *deploy.Spec.Replicas
		deploy.Status = appsv1.DeploymentStatus{ObservedGeneration: deploy.Generation, Replicas: n, ReadyReplicas: n, UpdatedReplicas: n, AvailableReplicas: n}
		objects = append(objects, deploy)
	}
	for _, obj := range objects {
		if err := api.Status().Update(h.t.Context(), obj); err != nil {
			h.t.Fatal(err)
		}
	}
}

func (h *harness) ready(name string) *v1beta1.VirtualCluster {
	h.t.Helper()
	h.mustReconcile(name)
	h.controlPlaneUp(name)
	vc := h.mustReconcile(name)
	if vc.Status.Phase != v1beta1.PhaseReady {
		h.t.Fatalf("phase %s, conditions %+v", vc.Status.Phase, vc.Status.Conditions)
	}
	return vc
}

func TestNameRules(t *testing.T) {
	h := newHarness(t)
	for name, ok := range map[string]bool{
		"names-ok":              true,
		"ivan-system":           false,
		"a.b":                   false,
		"a--b":                  false,
		"a-b-c":                 true,
		strings.Repeat("x", 40): true,
		strings.Repeat("x", 41): false,
	} {
		err := api.Create(t.Context(), cluster(name), client.DryRunAll)
		if (err == nil) != ok {
			t.Errorf("%s: %v", name, err)
		}
	}
	for text, ok := range map[string]bool{"example.com/pool=dev": true, "pool=": true, "a b=c": false, "/pool=dev": false, "pool=a,b": false} {
		vc := cluster("selector")
		key, value, _ := strings.Cut(text, "=")
		vc.Spec.NodeSelector = map[string]v1beta1.LabelValue{key: v1beta1.LabelValue(value)}
		if err := api.Create(t.Context(), vc, client.DryRunAll); (err == nil) != ok {
			t.Errorf("nodeSelector %q: %v", text, err)
		}
	}
	bad := cluster("owner")
	bad.Spec.Owner.Name = "system:admin"
	if err := h.Client.Create(t.Context(), bad, client.DryRunAll); err == nil {
		t.Error("an owner with a system: prefix was accepted")
	}
}

func TestTeamIsSetOnce(t *testing.T) {
	h := newHarness(t)
	for team, ok := range map[string]bool{
		"payments":              true,
		strings.Repeat("x", 63): true,
		strings.Repeat("x", 64): false,
		"Payments":              false,
		"a.b":                   false,
		"-a":                    false,
	} {
		vc := cluster("team-name")
		vc.Spec.Team = team
		if err := api.Create(t.Context(), vc, client.DryRunAll); (err == nil) != ok {
			t.Errorf("%s: %v", team, err)
		}
	}
	with, without := cluster("team-with"), cluster("team-without")
	with.Spec.Team = "payments"
	h.create(with)
	h.create(without)
	patch := func(name, body string) error {
		return api.Patch(t.Context(), cluster(name), client.RawPatch(types.MergePatchType, []byte(body)))
	}
	if err := patch("team-without", `{"spec":{"team":"payments"}}`); err != nil {
		t.Errorf("setting the team once: %v", err)
	}
	for _, name := range []string{"team-with", "team-without"} {
		for _, body := range []string{`{"spec":{"team":null}}`, `{"spec":{"team":"billing"}}`} {
			if err := patch(name, body); err == nil || !strings.Contains(err.Error(), "team cannot change once it is set") {
				t.Errorf("%s %s: %v", name, body, err)
			}
		}
		vc := cluster(name)
		if err := api.Patch(t.Context(), vc, client.RawPatch(types.MergePatchType, []byte(`{"spec":{"lifetime":{"maxAge":"9d"}}}`))); err != nil {
			t.Errorf("%s: another field: %v", name, err)
		}
	}
}

func TestOwnerRules(t *testing.T) {
	h := newHarness(t)
	const (
		user, label, needs, same = "the name of a user has", "is a DNS label", "needs team", "team must be the owner"
	)
	long := strings.Repeat("x", 253)
	for _, c := range []struct {
		kind       v1beta1.OwnerKind
		name, team string
		reason     string // Empty means accepted.
	}{
		{"User", "Anna.B+x_1%@example.com", "", ""},
		{"User", "anna", "payments", ""},
		{"User", long, "", ""},
		{"User", long + "x", "", "may not be more than 253"},
		{"User", "system:masters", "", user},
		{"User", "-anna", "", user},
		{"User", "a/b", "", user},
		{"User", "", "", "spec.owner.name"},
		{"Team", "payments", "payments", ""},
		{"Team", "payments", "", needs},
		{"Team", "payments", "billing", same},
		{"Team", "a@example.com", "payments", label},
		{"Robot", "ci", "payments", ""},
		{"Robot", strings.Repeat("x", 63), "payments", ""},
		{"Robot", "ci", "", needs},
		{"Robot", strings.Repeat("x", 64), "payments", label},
		{"Robot", "CI", "payments", label},
		{"Group", "payments", "payments", "Unsupported value"},
		{"", "anna", "", "Unsupported value"},
	} {
		vc := cluster("owner-rules")
		vc.Spec.Owner, vc.Spec.Team = v1beta1.Owner{Kind: c.kind, Name: c.name}, c.team
		expect(t, fmt.Sprintf("%s %q team %q", c.kind, c.name, c.team), c.reason, api.Create(t.Context(), vc, client.DryRunAll))
	}

	h.create(cluster("handed-over"))
	for _, c := range []struct{ name, spec, reason string }{
		{"to another person", `{"owner":{"name":"ben@example.com"}}`, ""},
		{"to a team without setting it", `{"owner":{"kind":"Team","name":"payments"}}`, needs},
		{"to a team", `{"owner":{"kind":"Team","name":"payments"},"team":"payments"}`, ""},
		{"to another team", `{"owner":{"kind":"Team","name":"billing"}}`, same},
		{"to a robot of the team", `{"owner":{"kind":"Robot","name":"ci"}}`, ""},
		{"back to a person", `{"owner":{"kind":"User","name":"anna@example.com"}}`, ""},
	} {
		expect(t, "a cluster goes "+c.name, c.reason, api.Patch(t.Context(), cluster("handed-over"), client.RawPatch(types.MergePatchType, []byte(`{"spec":`+c.spec+`}`))))
	}
}

// expect wants success when reason is empty and a refusal with this text otherwise.
func expect(t *testing.T, name, reason string, err error) {
	t.Helper()
	if reason != "" {
		refused(t, name, reason, err)
	} else if err != nil {
		t.Errorf("%s: %v", name, err)
	}
}

func TestSpecRules(t *testing.T) {
	const canonical, never = "canonical form", "never opened"
	entries := func(n int, entry string) string {
		return `{"egress":{"allow":[` + strings.TrimSuffix(strings.Repeat(entry+",", n), ",") + `]}}`
	}
	cidr := func(c string) string { return entries(1, `{"cidr":"`+c+`"}`) }
	port := func(p string) string { return entries(1, `{"cidr":"198.51.100.0/24","ports":[`+p+`]}`) }
	for _, c := range []struct{ spec, reason string }{
		{`{"egress":{"internet":false}}`, ""},
		{cidr("198.51.100.0/24"), ""},
		{cidr("10.0.0.0/8"), ""},
		{cidr("192.0.2.1/32"), ""},
		{cidr("2001:db8::/32"), ""},
		{cidr("fd00::/8"), ""},
		{cidr("198.51.100.1/24"), canonical},
		{cidr("198.51.100.0"), canonical},
		{cidr("2001:DB8::/32"), canonical},
		{cidr("2001:db8:0::/48"), canonical},
		{cidr("::ffff:10.0.0.0/104"), canonical},
		{cidr("anywhere"), canonical},
		{cidr("0.0.0.0/0"), never},
		{cidr("::/0"), never},
		{cidr("0.0.0.0/8"), never},
		{cidr("0.1.0.0/16"), never},
		{cidr("127.0.0.1/32"), never},
		{cidr("126.0.0.0/7"), never},
		{cidr("169.254.169.254/32"), never},
		{cidr("169.0.0.0/8"), never},
		{cidr("224.0.0.0/24"), never},
		{cidr("240.1.0.0/16"), never},
		{cidr("::1/128"), never},
		{cidr("::/128"), never},
		{cidr("fe80::/64"), never},
		{cidr("ff02::/16"), never},
		{entries(32, `{"cidr":"198.51.100.0/24"}`), ""},
		{entries(33, `{"cidr":"198.51.100.0/24"}`), "must have at most 32 items"},
		{port(`{"protocol":"TCP","port":5432},{"protocol":"UDP","port":8000,"endPort":8099}`), ""},
		{port(`{"protocol":"TCP","port":80,"endPort":80}`), ""},
		{port(`{"protocol":"TCP","port":80,"endPort":79}`), "endPort must not be below port"},
		{port(`{"protocol":"TCP","port":0}`), "greater than or equal to 1"},
		{port(`{"protocol":"TCP","port":65536}`), "less than or equal to 65535"},
		{port(`{"protocol":"SCTP","port":80}`), "Unsupported value"},
		{port(strings.TrimSuffix(strings.Repeat(`{"protocol":"TCP","port":80},`, 9), ",")), "must have at most 8 items"},
		{`{"routing":{"gateway":"Shared"}}`, ""},
		{`{"routing":{"gateway":"Other"}}`, "Unsupported value"},
		{`{"lifetime":{"idleTimeout":"7d","maxAge":"30d"}}`, ""},
		{`{"lifetime":{"idleTimeout":"48h","maxAge":"2d"}}`, ""},
		{`{"lifetime":{"idleTimeout":"100d"}}`, ""},
		{`{"lifetime":{"maxAge":"1h"}}`, ""},
		{`{"lifetime":{"idleTimeout":"49h","maxAge":"2d"}}`, "must not be above maxAge"},
		{`{"lifetime":{"idleTimeout":"3d","maxAge":"71h"}}`, "must not be above maxAge"},
		{`{"lifetime":{"idleTimeout":"1w"}}`, "should match"},
		{`{"lifetime":{"maxAge":"0d"}}`, "should match"},
		{`{"budget":{"cpu":"0"}}`, "must be above zero"},
		{`{"budget":{"memory":"-1Gi"}}`, "must be above zero"},
		{`{"budget":{"ephemeralStorage":"-1"}}`, "must be above zero"},
		{`{"budget":{"storage":"-1Gi"}}`, "must not be negative"},
		{`{"budget":{"cpu":"500m","storage":"0"}}`, ""},
		{`{"controlPlane":{"storage":{"size":"-5Gi"}}}`, "must be above zero"},
		{`{"controlPlane":{"storage":{"size":"10Gi"}}}`, ""},
	} {
		vc := cluster("spec-rules")
		if err := json.Unmarshal([]byte(c.spec), &vc.Spec); err != nil {
			t.Fatal(err)
		}
		expect(t, c.spec, c.reason, api.Create(t.Context(), vc, client.DryRunAll))
	}

	vc := cluster("spec-defaults")
	if err := api.Create(t.Context(), vc, client.DryRunAll); err != nil {
		t.Fatal(err)
	}
	if want := resource.MustParse("20Gi"); vc.Spec.Budget.EphemeralStorage.Cmp(want) != 0 {
		t.Errorf("ephemeral storage %v, want the default", vc.Spec.Budget.EphemeralStorage.String())
	}
	if vc.Spec.Egress.Internet == nil || !*vc.Spec.Egress.Internet || vc.Spec.Routing.Gateway != v1beta1.RoutingNone || vc.Spec.Lifetime != (v1beta1.Lifetime{}) {
		t.Errorf("defaults %+v %+v %+v", vc.Spec.Egress, vc.Spec.Routing, vc.Spec.Lifetime)
	}
}

func TestTheVolumeOfTheDatabaseIsChosenOnce(t *testing.T) {
	const reason = "controlPlane.storage cannot change after the creation"
	with, without := cluster("storage-with"), cluster("storage-without")
	with.Spec.ControlPlane.Storage = &v1beta1.ControlPlaneStorage{ClassName: new("fast"), Size: resource.MustParse("10Gi")}
	for _, vc := range []*v1beta1.VirtualCluster{with, without} {
		if err := api.Create(t.Context(), vc); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = api.Delete(context.Background(), vc) })
	}
	change := func(vc *v1beta1.VirtualCluster, to *v1beta1.ControlPlaneStorage) error {
		changed := vc.DeepCopy()
		changed.Spec.ControlPlane.Storage = to
		changed.Spec.Budget.Pods++
		return api.Update(t.Context(), changed, client.DryRunAll)
	}
	expect(t, "the same", "", change(with, with.Spec.ControlPlane.Storage))
	expect(t, "still none", "", change(without, nil))
	expect(t, "another class", reason, change(with, &v1beta1.ControlPlaneStorage{ClassName: new("slow"), Size: resource.MustParse("10Gi")}))
	expect(t, "removed", reason, change(with, nil))
	expect(t, "added later", reason, change(without, with.Spec.ControlPlane.Storage))
}

func TestReconcileIsIdempotent(t *testing.T) {
	h := newHarness(t).withConsole().withGateway()
	vc := cluster("idem")
	vc.Spec.Owner, vc.Spec.Team = v1beta1.Owner{Kind: v1beta1.OwnerRobot, Name: "ci"}, "payments"
	vc.Spec.Egress = v1beta1.Egress{Internet: new(false), Allow: []v1beta1.EgressRange{{CIDR: "198.51.100.0/24"}}}
	vc.Spec.Routing.Gateway = v1beta1.RoutingShared
	vc.Spec.Lifetime = v1beta1.Lifetime{IdleTimeout: "7d", MaxAge: "30d"}
	h.create(vc)
	h.ready("idem")
	h.writes.Store(0)
	h.virtual.ClearActions()
	for range 3 {
		h.mustReconcile("idem")
	}
	if n := h.writes.Load(); n != 0 {
		t.Errorf("%d host writes on a settled cluster", n)
	}
	for _, action := range h.virtual.Actions() {
		if action.GetVerb() != "get" {
			t.Errorf("virtual write: %v", action)
		}
	}
}

func TestDriftIsCorrected(t *testing.T) {
	h := newHarness(t)
	h.create(cluster("drift"))
	h.ready("drift")
	ns := names.WorkloadNamespace("drift")

	quota := &corev1.ResourceQuota{}
	h.get(quota, ns, controlplane.BudgetName)
	quota.Spec.Hard[corev1.ResourceLimitsCPU] = resource.MustParse("1000")
	policy := &networkingv1.NetworkPolicy{}
	h.get(policy, names.SystemNamespace("drift"), "default-deny")
	policy.Spec.Ingress = []networkingv1.NetworkPolicyIngressRule{{}}
	namespace := &corev1.Namespace{}
	h.get(namespace, "", ns)
	namespace.Labels["pod-security.kubernetes.io/enforce"] = "privileged"
	sts := &appsv1.StatefulSet{}
	h.get(sts, names.SystemNamespace("drift"), names.ComponentAPIServer)
	sts.Spec.Template.Spec.Containers[0].Image = "changed"
	for _, obj := range []client.Object{quota, policy, namespace, sts} {
		if err := api.Update(t.Context(), obj); err != nil {
			t.Fatal(err)
		}
	}
	h.mustReconcile("drift")
	h.get(quota, ns, controlplane.BudgetName)
	h.get(policy, names.SystemNamespace("drift"), "default-deny")
	h.get(namespace, "", ns)
	h.get(sts, names.SystemNamespace("drift"), names.ComponentAPIServer)
	if got := quota.Spec.Hard[corev1.ResourceLimitsCPU]; got.String() != "10" {
		t.Errorf("quota %s", got.String())
	}
	if len(policy.Spec.Ingress) != 0 {
		t.Error("ingress rule survived")
	}
	if namespace.Labels["pod-security.kubernetes.io/enforce"] != "baseline" {
		t.Error("pod security label survived")
	}
	if sts.Spec.Template.Spec.Containers[0].Image != "a" {
		t.Error("image survived")
	}
}

func TestForeignNamespaceIsNotTouched(t *testing.T) {
	h := newHarness(t)
	foreign := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "vc-foreign"}}
	if err := api.Create(t.Context(), foreign); err != nil {
		t.Fatal(err)
	}
	h.create(cluster("foreign"))
	vc := h.mustReconcile("foreign")
	conflict := meta.FindStatusCondition(vc.Status.Conditions, v1beta1.ConditionNamespaceConflict)
	if vc.Status.Phase != v1beta1.PhaseBlocked || conflict == nil || conflict.Status != metav1.ConditionTrue || conflict.Reason != "NamespaceForeign" {
		t.Errorf("phase %s, condition %+v", vc.Status.Phase, conflict)
	}
	if err := api.Delete(t.Context(), vc); err != nil {
		t.Fatal(err)
	}
	_ = h.reconcile("foreign")
	h.get(foreign, "", "vc-foreign")
	if !foreign.DeletionTimestamp.IsZero() || len(foreign.Labels) != 1 {
		t.Errorf("foreign namespace changed: %+v", foreign.ObjectMeta)
	}
}

func TestAdminBindingIsRestored(t *testing.T) {
	h := newHarness(t)
	h.create(cluster("binding"))
	h.ready("binding")
	bindings := h.virtual.RbacV1().ClusterRoleBindings()
	want := []rbacv1.Subject{{Kind: "Group", APIGroup: rbacv1.GroupName, Name: "fastcluster:admins"}}
	got, err := bindings.Get(t.Context(), adminBinding, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if got.RoleRef.Name != "cluster-admin" || !slices.Equal(got.Subjects, want) {
		t.Errorf("binding %+v", got)
	}
	got.Subjects = []rbacv1.Subject{{Kind: "User", APIGroup: rbacv1.GroupName, Name: "someone"}}
	if _, err := bindings.Update(t.Context(), got, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	h.mustReconcile("binding")
	if got, _ = bindings.Get(t.Context(), adminBinding, metav1.GetOptions{}); !slices.Equal(got.Subjects, want) {
		t.Errorf("subjects %+v", got.Subjects)
	}
}

func TestOwnerStaysOutOfTheVirtualCluster(t *testing.T) {
	h := newHarness(t)
	h.create(cluster("change"))
	h.ready("change")
	secret := func() *corev1.Secret {
		out := &corev1.Secret{}
		h.get(out, names.SystemNamespace("change"), names.KubeconfigSecret)
		return out
	}
	first := secret()
	cert, err := pki.ParseCert(first.Data["client.crt"])
	if err != nil {
		t.Fatal(err)
	}
	if cert.Subject.CommonName != "fastcluster:kubeconfig" || !slices.Equal(cert.Subject.Organization, []string{"fastcluster:admins"}) {
		t.Errorf("subject %s", cert.Subject)
	}
	bindings, err := h.virtual.RbacV1().ClusterRoleBindings().List(t.Context(), metav1.ListOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if text := fmt.Sprint(bindings.Items); strings.Contains(text, "dev@example.com") {
		t.Errorf("a binding names the owner: %s", text)
	}

	patch := `{"spec":{"owner":{"kind":"Team","name":"payments"},"team":"payments"}}`
	if err := api.Patch(t.Context(), cluster("change"), client.RawPatch(types.MergePatchType, []byte(patch))); err != nil {
		t.Fatal(err)
	}
	h.virtual.ClearActions()
	h.mustReconcile("change")
	for _, action := range h.virtual.Actions() {
		if action.GetVerb() != "get" {
			t.Errorf("virtual write after a change of the owner: %v", action)
		}
	}
	if secret().ResourceVersion != first.ResourceVersion {
		t.Error("a change of the owner changed the Secret kubeconfig")
	}
}

func TestSettingsReachTheSyncer(t *testing.T) {
	h := newHarness(t)
	h.Settings.AppGateway = appGateway(t)
	for name, value := range map[string]v1beta1.RoutingGateway{"routed": v1beta1.RoutingShared, "unrouted": v1beta1.RoutingNone} {
		vc := cluster(name)
		vc.Spec.Routing.Gateway = value
		h.create(vc)
		h.mustReconcile(name)
		deploy := &appsv1.Deployment{}
		h.get(deploy, names.SystemNamespace(name), names.ComponentSyncer)
		command := deploy.Spec.Template.Spec.Containers[0].Command
		if got := slices.Contains(command, "--app-gateway=gateways/shared/https") && slices.Contains(command, "--app-domain=apps.example.com"); got != (value == v1beta1.RoutingShared) {
			t.Errorf("%s: %q", name, command)
		}
	}
}

func TestSyncerStateBecomesConditions(t *testing.T) {
	h := newHarness(t)
	vc := cluster("state")
	vc.Spec.StorageClasses = []v1beta1.StorageClass{{Name: "a", Default: true}, {Name: "b", Default: true}}
	if err := api.Create(t.Context(), vc.DeepCopy()); err == nil {
		t.Error("two default classes were accepted")
	}
	vc.Spec.StorageClasses[0].Default = false
	h.create(vc)
	vc = h.ready("state")
	if meta.IsStatusConditionTrue(vc.Status.Conditions, v1beta1.ConditionSyncPaused) || meta.IsStatusConditionTrue(vc.Status.Conditions, v1beta1.ConditionHostObjectsHeld) {
		t.Errorf("conditions %+v", vc.Status.Conditions)
	}
	syncer := &appsv1.Deployment{}
	h.get(syncer, names.SystemNamespace("state"), names.ComponentSyncer)
	if command := strings.Join(syncer.Spec.Template.Spec.Containers[0].Command, " "); !strings.Contains(command, "--storage-classes=a,b --default-storage-class=b") {
		t.Error(command)
	}

	state := &corev1.ConfigMap{}
	h.get(state, names.SystemNamespace("state"), names.StateConfigMap)
	write := func(data map[string]string) *v1beta1.VirtualCluster {
		state.Data = data
		if err := api.Update(t.Context(), state); err != nil {
			t.Fatal(err)
		}
		return h.mustReconcile("state")
	}
	vc = write(map[string]string{
		names.StatePaused: "another database\x1b[31m", names.StateHeldCount: "2", names.StateHeld: "Pod a u1\nService b u2",
	})
	paused := meta.FindStatusCondition(vc.Status.Conditions, v1beta1.ConditionSyncPaused)
	held := meta.FindStatusCondition(vc.Status.Conditions, v1beta1.ConditionHostObjectsHeld)
	if paused.Status != metav1.ConditionTrue || !strings.HasPrefix(paused.Message, "another database?[31m; Pods keep running") {
		t.Errorf("%+v", paused)
	}
	if held.Status != metav1.ConditionTrue || !strings.HasSuffix(held.Message, ": Pod a u1, Service b u2") {
		t.Errorf("%+v", held)
	}
	vc = write(map[string]string{names.StatePaused: strings.Repeat("x", 100000), names.StateHeldCount: "-1", names.StateHeld: "y"})
	paused = meta.FindStatusCondition(vc.Status.Conditions, v1beta1.ConditionSyncPaused)
	if len(paused.Message) > 700 || meta.IsStatusConditionTrue(vc.Status.Conditions, v1beta1.ConditionHostObjectsHeld) {
		t.Errorf("conditions %+v", vc.Status.Conditions)
	}
}

func TestDNS(t *testing.T) {
	h := newHarness(t)
	vc := cluster("dns")
	vc.Spec.DNS.Upstreams = []string{"not-an-address"}
	if err := api.Create(t.Context(), vc.DeepCopy()); err == nil {
		t.Error("an upstream that is not an address was accepted")
	}
	vc.Spec.DNS.Upstreams = []string{"192.0.2.53", "2001:db8::53"}
	h.create(vc)
	h.ready("dns")
	ns := names.SystemNamespace("dns")
	address := func(name string) string {
		s := &corev1.Service{}
		h.get(s, ns, name)
		return s.Spec.ClusterIP
	}
	secret, server := &corev1.Secret{}, &corev1.Secret{}
	h.get(secret, ns, names.ComponentDNS)
	h.get(server, ns, "apiserver")
	corefile := string(secret.Data["Corefile"])
	for _, want := range []string{
		address(names.APIService) + " kubernetes.default.svc.cluster.local\n",
		address(names.DNSService) + " kube-dns.kube-system.svc.cluster.local\n",
		"kubernetes cluster.local 10.0.0.0/8 ",
		"forward . 192.0.2.53 2001:db8::53 {",
	} {
		if !strings.Contains(corefile, want) {
			t.Errorf("%q is missing in\n%s", want, corefile)
		}
	}
	if strings.Count(corefile, "fallthrough") != 1 {
		t.Error("only the block hosts may pass a name on")
	}
	cert, err := pki.ParseCert(server.Data["tls.crt"])
	if err != nil {
		t.Fatal(err)
	}
	// Every Pod gets this address as KUBERNETES_SERVICE_HOST.
	if err := cert.VerifyHostname(address(names.APIService)); err != nil {
		t.Error(err)
	}
	role, err := h.virtual.RbacV1().ClusterRoles().Get(t.Context(), dnsRole, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	role.Rules = nil
	if _, err := h.virtual.RbacV1().ClusterRoles().Update(t.Context(), role, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	h.mustReconcile("dns")
	if role, err = h.virtual.RbacV1().ClusterRoles().Get(t.Context(), dnsRole, metav1.GetOptions{}); err != nil || len(role.Rules) == 0 {
		t.Errorf("the rights of the DNS server were not restored: %v", err)
	}
}

func TestDeveloperCertificateIsRenewed(t *testing.T) {
	h := newHarness(t)
	h.create(cluster("renew"))
	h.ready("renew")
	ns := names.SystemNamespace("renew")
	first, api1 := &corev1.Secret{}, &corev1.Secret{}
	h.get(first, ns, names.KubeconfigSecret)
	h.get(api1, ns, "apiserver")
	h.now = h.now.Add(17 * time.Hour)
	h.mustReconcile("renew")
	second, api2 := &corev1.Secret{}, &corev1.Secret{}
	h.get(second, ns, names.KubeconfigSecret)
	h.get(api2, ns, "apiserver")
	if string(first.Data["kubeconfig"]) == string(second.Data["kubeconfig"]) {
		t.Error("kubeconfig was not renewed")
	}
	if api1.ResourceVersion != api2.ResourceVersion {
		t.Error("API server certificates were renewed too early")
	}
}

func TestDeletionPolicy(t *testing.T) {
	for _, policy := range []v1beta1.RetentionPolicy{v1beta1.Retain, v1beta1.Delete} {
		t.Run(string(policy), func(t *testing.T) {
			h := newHarness(t)
			name := "del-" + strings.ToLower(string(policy))
			vc := cluster(name)
			vc.Spec.DeletionPolicy.PersistentVolumeClaims = policy
			vc.Spec.Owner, vc.Spec.Team = v1beta1.Owner{Kind: v1beta1.OwnerTeam, Name: "payments"}, "payments"
			h.create(vc)
			h.ready(name)
			if err := api.Delete(t.Context(), vc); err != nil {
				t.Fatal(err)
			}
			system := &corev1.Namespace{}
			if policy == v1beta1.Delete {
				h.mustReconcile(name)
				h.get(system, "", names.SystemNamespace(name))
				if system.DeletionTimestamp.IsZero() {
					t.Error("system namespace is not deleted")
				}
				return
			}
			_ = h.reconcile(name)
			h.get(system, "", names.SystemNamespace(name))
			if !system.DeletionTimestamp.IsZero() || system.Labels[names.LabelRetained] != "true" {
				t.Fatalf("system namespace %+v", system.ObjectMeta)
			}
			if owner := system.Annotations[names.AnnotationOwner]; owner != "Team/payments" {
				t.Errorf("owner %q", owner)
			}
			h.get(&corev1.PersistentVolumeClaim{}, system.Name, names.StatePVC)
			if err := api.Get(t.Context(), client.ObjectKey{Namespace: system.Name, Name: names.PKISecret}, &corev1.Secret{}); !apierrors.IsNotFound(err) {
				t.Errorf("CA keys survived: %v", err)
			}
		})
	}
}

// TestRetainAfterTheWorkloadNamespaceIsGone is the usual order when the workload namespace has no volumes: it disappears
// while Pods of the control plane still stop.
func TestRetainAfterTheWorkloadNamespaceIsGone(t *testing.T) {
	h := newHarness(t)
	vc := cluster("del-late")
	vc.Spec.DeletionPolicy.PersistentVolumeClaims = v1beta1.Retain
	h.create(vc)
	h.ready("del-late")
	workload := &corev1.Namespace{}
	h.get(workload, "", names.WorkloadNamespace("del-late"))
	if err := api.Delete(t.Context(), workload); err != nil {
		t.Fatal(err)
	}
	// The namespace controller does not run here.
	if err := api.DeleteAllOf(t.Context(), &rbacv1.RoleBinding{}, client.InNamespace(workload.Name)); err != nil {
		t.Fatal(err)
	}
	h.get(workload, "", workload.Name)
	workload.Spec.Finalizers = nil
	if err := api.SubResource("finalize").Update(t.Context(), workload); err != nil {
		t.Fatal(err)
	}
	if err := api.Delete(t.Context(), vc); err != nil {
		t.Fatal(err)
	}
	if err := h.reconcile("del-late"); err != nil {
		t.Fatal(err)
	}
	system := &corev1.Namespace{}
	h.get(system, "", names.SystemNamespace("del-late"))
	if system.Labels[names.LabelRetained] != "true" {
		t.Errorf("system namespace %+v", system.ObjectMeta)
	}
}
