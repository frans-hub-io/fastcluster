// Copyright The FastCluster Authors.
// SPDX-License-Identifier: Apache-2.0

package syncer

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	reviewv1 "k8s.io/api/admission/v1"
	admissionv1 "k8s.io/api/admissionregistration/v1"
	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/apiutil"

	"github.com/frans-hub-io/fastcluster/internal/controlplane"
	"github.com/frans-hub-io/fastcluster/internal/names"
	"github.com/frans-hub-io/fastcluster/internal/translate"
)

// marker is in every value that a developer chooses in these tests.
const marker = "zzleak"

func hostNetwork(spec *corev1.PodSpec) { spec.HostNetwork = true }

func podSpec(change func(*corev1.PodSpec)) corev1.PodSpec {
	spec := corev1.PodSpec{Containers: []corev1.Container{{Name: marker, Image: "example.com/" + marker}}}
	if change != nil {
		change(&spec)
	}
	return spec
}

// templated returns one object of each kind that makes Pods, with the path of the Pod spec in it.
func templated(namespace string, spec corev1.PodSpec) map[string]client.Object {
	labels := map[string]string{"app": marker}
	in := func(name string) metav1.ObjectMeta {
		return metav1.ObjectMeta{Namespace: namespace, Name: marker + name}
	}
	template := corev1.PodTemplateSpec{ObjectMeta: metav1.ObjectMeta{Labels: labels}, Spec: spec}
	once := *template.DeepCopy()
	once.Spec.RestartPolicy = corev1.RestartPolicyNever
	selector := &metav1.LabelSelector{MatchLabels: labels}
	return map[string]client.Object{
		"spec|Pod":                  &corev1.Pod{ObjectMeta: in("-pod"), Spec: spec},
		"template.spec|PodTemplate": &corev1.PodTemplate{ObjectMeta: in("-template"), Template: template},
		"spec.template.spec|ReplicationController":    &corev1.ReplicationController{ObjectMeta: in("-rc"), Spec: corev1.ReplicationControllerSpec{Selector: labels, Template: &template}},
		"spec.template.spec|Deployment":               &appsv1.Deployment{ObjectMeta: in("-deploy"), Spec: appsv1.DeploymentSpec{Selector: selector, Template: template}},
		"spec.template.spec|ReplicaSet":               &appsv1.ReplicaSet{ObjectMeta: in("-rs"), Spec: appsv1.ReplicaSetSpec{Selector: selector, Template: template}},
		"spec.template.spec|StatefulSet":              &appsv1.StatefulSet{ObjectMeta: in("-sts"), Spec: appsv1.StatefulSetSpec{Selector: selector, Template: template}},
		"spec.template.spec|DaemonSet":                &appsv1.DaemonSet{ObjectMeta: in("-ds"), Spec: appsv1.DaemonSetSpec{Selector: selector, Template: template}},
		"spec.template.spec|Job":                      &batchv1.Job{ObjectMeta: in("-job"), Spec: batchv1.JobSpec{Template: once}},
		"spec.jobTemplate.spec.template.spec|CronJob": &batchv1.CronJob{ObjectMeta: in("-cron"), Spec: batchv1.CronJobSpec{Schedule: "@yearly", JobTemplate: batchv1.JobTemplateSpec{Spec: batchv1.JobSpec{Template: once}}}},
	}
}

func claim(namespace, name string, change func(*corev1.PersistentVolumeClaimSpec)) *corev1.PersistentVolumeClaim {
	c := &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name}, Spec: corev1.PersistentVolumeClaimSpec{
		AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
		Resources:   corev1.VolumeResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceStorage: resource.MustParse("1Gi")}},
	}}
	change(&c.Spec)
	return c
}

func fromBlock(namespace, name string) *networkingv1.NetworkPolicy {
	return &networkingv1.NetworkPolicy{ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name}, Spec: networkingv1.NetworkPolicySpec{
		Ingress: []networkingv1.NetworkPolicyIngressRule{{From: []networkingv1.NetworkPolicyPeer{{IPBlock: &networkingv1.IPBlock{CIDR: "0.0.0.0/0"}}}}},
	}}
}

func ingress(namespace string) *networkingv1.Ingress {
	return &networkingv1.Ingress{ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: marker}, Spec: networkingv1.IngressSpec{
		DefaultBackend: &networkingv1.IngressBackend{Service: &networkingv1.IngressServiceBackend{Name: marker, Port: networkingv1.ServiceBackendPort{Number: 80}}},
	}}
}

func testCluster() Cluster {
	return Cluster{Name: "a", UID: "uid", APIAddress: "198.51.100.1", DNSAddress: "198.51.100.2", Domain: "cluster.local", StorageClasses: []string{"fast"}, Egress: internet()}
}

func post(h http.Handler, body []byte) *httptest.ResponseRecorder {
	out := httptest.NewRecorder()
	h.ServeHTTP(out, httptest.NewRequest(http.MethodPost, "/warnings", bytes.NewReader(body)))
	return out
}

// ask sends an object the way the API server does.
func ask(t *testing.T, h http.Handler, object client.Object) []string {
	t.Helper()
	gvk, err := apiutil.GVKForObject(object, scheme)
	if err != nil {
		t.Fatal(err)
	}
	object.GetObjectKind().SetGroupVersionKind(gvk)
	raw, err := json.Marshal(object)
	if err != nil {
		t.Fatal(err)
	}
	body, err := json.Marshal(reviewv1.AdmissionReview{Request: &reviewv1.AdmissionRequest{UID: "u1", Namespace: "shop", Object: runtime.RawExtension{Raw: raw}}})
	if err != nil {
		t.Fatal(err)
	}
	answer, out := post(h, body), reviewv1.AdmissionReview{}
	if err := json.Unmarshal(answer.Body.Bytes(), &out); answer.Code != http.StatusOK || err != nil || out.Response == nil {
		t.Fatalf("%s: %d %s", gvk.Kind, answer.Code, answer.Body)
	}
	if !out.Response.Allowed || out.Response.UID != "u1" || out.Response.Patch != nil || out.APIVersion != "admission.k8s.io/v1" {
		t.Errorf("%s: %+v", gvk.Kind, out)
	}
	for _, w := range out.Response.Warnings {
		if len(w) > maxWarningLength || strings.Contains(w, marker) {
			t.Errorf("%s: warning %q", gvk.Kind, w)
		}
	}
	return out.Response.Warnings
}

func TestWarningsNameTheField(t *testing.T) {
	h := NewWarnings(testCluster())
	for key, object := range templated("shop", podSpec(hostNetwork)) {
		path, kind, _ := strings.Cut(key, "|")
		if got := ask(t, h, object); !slices.Equal(got, []string{path + ".hostNetwork: not allowed; the Pod will not start"}) {
			t.Errorf("%s: %q", kind, got)
		}
	}
	for key, object := range templated("shop", podSpec(func(s *corev1.PodSpec) { s.SchedulingGates = []corev1.PodSchedulingGate{{Name: "example.com/wait"}} })) {
		if got := ask(t, h, object); len(got) > 0 {
			t.Errorf("%s without a problem: %q", key, got)
		}
	}
	accepted := func(change func(*corev1.Pod)) *corev1.Pod {
		p := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: marker}, Spec: podSpec(hostNetwork)}
		change(p)
		return p
	}
	routed := testCluster()
	routed.AppGateway, routed.AppDomain = &controlplane.Listener{}, "apps.example.com"
	for name, c := range map[string]struct {
		cluster Cluster
		object  client.Object
		want    []string
	}{
		"nodeName":      {testCluster(), &corev1.Pod{Spec: podSpec(func(s *corev1.PodSpec) { s.NodeName = marker })}, []string{"spec.nodeName: only the scheduler sets it; the Pod will not start"}},
		"running Pod":   {testCluster(), accepted(func(p *corev1.Pod) { p.Finalizers = []string{Finalizer} }), nil},
		"finished Pod":  {testCluster(), accepted(func(p *corev1.Pod) { p.Status.Phase = corev1.PodFailed }), nil},
		"priority":      {testCluster(), &corev1.Pod{Spec: podSpec(func(s *corev1.PodSpec) { s.PriorityClassName = marker })}, []string{"spec.priorityClassName: has no effect here"}},
		"StorageClass":  {testCluster(), claim("", marker, func(s *corev1.PersistentVolumeClaimSpec) { s.StorageClassName = new(marker) }), []string{"spec.storageClassName: this StorageClass is not available in this cluster; the volume will not be created"}},
		"no class":      {testCluster(), claim("", marker, func(*corev1.PersistentVolumeClaimSpec) {}), []string{"spec.storageClassName: this StorageClass is not available in this cluster; the volume will not be created"}},
		"good claim":    {testCluster(), claim("", marker, func(s *corev1.PersistentVolumeClaimSpec) { s.StorageClassName = new("fast") }), nil},
		"volumeName":    {testCluster(), claim("", marker, func(s *corev1.PersistentVolumeClaimSpec) { s.StorageClassName, s.VolumeName = new("fast"), marker }), []string{"spec.volumeName: not supported in this cluster; the volume will not be created"}},
		"NetworkPolicy": {testCluster(), fromBlock("", marker), []string{"spec.ingress[0].from[0].ipBlock: address blocks outside the cluster cannot be opened as a source; select Pods by label; the Pods stay closed for this peer"}},
		"LoadBalancer":  {testCluster(), &corev1.Service{Spec: corev1.ServiceSpec{Type: corev1.ServiceTypeLoadBalancer, ExternalIPs: []string{marker}}}, []string{"spec.type: has no effect here", "spec.externalIPs: has no effect here"}},
		"ClusterIP":     {testCluster(), &corev1.Service{Spec: corev1.ServiceSpec{Type: corev1.ServiceTypeClusterIP}}, nil},
		"Ingress":       {testCluster(), ingress(""), []string{"spec: an Ingress has no effect here"}},
		"routed":        {routed, ingress(""), []string{"spec: an Ingress has no effect here; use an HTTPRoute"}},
		"route":         {routed, route("", marker, "web--b.apps.example.com"), []string{"spec.hostnames[0]: must be <cluster>.<domain> or <label>--<cluster>.<domain>; the route gets no address"}},
		"good route":    {routed, route("", marker, "web--a.apps.example.com"), nil},
		"no Gateway":    {testCluster(), route("", marker, "web--b.apps.example.com"), nil},
		"other kind":    {testCluster(), &corev1.ConfigMap{Data: map[string]string{marker: marker}}, nil},
	} {
		if got := ask(t, NewWarnings(c.cluster), c.object); !slices.Equal(got, c.want) {
			t.Errorf("%s: got %q, want %q", name, got, c.want)
		}
	}
}

// TestWarningsRepeatNoValue calls the handler as a webhook of the developer could, with keys that no API server accepts.
func TestWarningsRepeatNoValue(t *testing.T) {
	h := NewWarnings(testCluster())
	keys := []string{marker, "0]." + marker, "a].hostNetwork: " + marker + "[1", "]\n" + marker, "[" + marker}
	object := &batchv1.CronJob{ObjectMeta: metav1.ObjectMeta{Name: marker}}
	object.Spec.JobTemplate.Spec.Template.Spec = podSpec(func(s *corev1.PodSpec) {
		s.NodeSelector, s.Containers[0].Resources.Limits = map[string]string{}, corev1.ResourceList{}
		for _, key := range keys {
			s.NodeSelector[key] = marker
			s.Containers[0].Resources.Limits[corev1.ResourceName(key)] = resource.MustParse("1")
		}
		s.SchedulerName, s.RuntimeClassName = marker, new(marker)
		s.Containers[0].SecurityContext = &corev1.SecurityContext{Capabilities: &corev1.Capabilities{Add: []corev1.Capability{marker}}}
	})
	got := ask(t, h, object)
	for _, want := range []string{"spec.jobTemplate.spec.template.spec.nodeSelector[*]: ", "spec.jobTemplate.spec.template.spec.containers[0].securityContext.capabilities.add[0]: "} {
		if !slices.ContainsFunc(got, func(w string) bool { return strings.HasPrefix(w, want) }) {
			t.Errorf("no warning %q in %q", want, got)
		}
	}

}

func TestWarningsOfLargeObjects(t *testing.T) {
	h := NewWarnings(testCluster())
	many := podSpec(func(s *corev1.PodSpec) { s.HostNetwork, s.HostPID = true, true })
	for i := range 11 {
		many.Containers = append(many.Containers, corev1.Container{Name: fmt.Sprint(marker, i), Ports: []corev1.ContainerPort{{ContainerPort: 80, HostPort: 80}}})
	}
	const text = ": not allowed; the Pod will not start"
	if got := ask(t, h, &corev1.Pod{Spec: many}); !slices.Equal(got, []string{"spec.hostNetwork" + text, "spec.hostPID" + text, "spec.containers[*].ports[*].hostPort" + text}) {
		t.Errorf("%q", got)
	}
	many.Containers[1].Ports[0].HostIP = marker
	probe := &corev1.Probe{ProbeHandler: corev1.ProbeHandler{HTTPGet: &corev1.HTTPGetAction{Host: marker}}}
	many.Containers[1].LivenessProbe, many.Containers[1].ReadinessProbe, many.Containers[1].StartupProbe = probe, probe, probe
	many.Containers[1].SecurityContext = &corev1.SecurityContext{Privileged: new(true), ProcMount: new(corev1.UnmaskedProcMount), SELinuxOptions: &corev1.SELinuxOptions{User: marker}}
	if got := ask(t, h, &corev1.Pod{Spec: many}); len(got) != maxWarnings+1 || got[0] != "spec.hostNetwork"+text || got[maxWarnings] != "and 2 more fields" {
		t.Errorf("%q", got)
	}
	if got := shortPath("spec.template.spec.containers", 20); got != "...spec.containers" {
		t.Error(got)
	}
	if got := shortPath("spec.template", 3); got != "...template" {
		t.Error(got)
	}
}

func TestWarningsKeepTheReason(t *testing.T) {
	spec := podSpec(func(s *corev1.PodSpec) {
		s.TerminationGracePeriodSeconds, s.Resources = new(int64(100000)), &corev1.ResourceRequirements{Limits: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1")}}
	})
	want := []string{"spec.terminationGracePeriodSeconds: must not exceed 24 hours; the Pod will not start", "spec.resources: set resources on the containers; the Pod will not start"}
	if got := ask(t, NewWarnings(testCluster()), &corev1.Pod{Spec: spec}); !slices.Equal(got, want) {
		t.Errorf("%q", got)
	}
}

func TestWarningsCoverClaimTemplates(t *testing.T) {
	h := NewWarnings(testCluster())
	bad := func(s *corev1.PersistentVolumeClaimSpec) {
		s.StorageClassName, s.DataSource = new(marker), &corev1.TypedLocalObjectReference{Kind: "PersistentVolumeClaim", Name: marker}
	}
	good := func(s *corev1.PersistentVolumeClaimSpec) { s.StorageClassName = new("fast") }
	volume := func(change func(*corev1.PersistentVolumeClaimSpec)) corev1.PodSpec {
		return podSpec(func(s *corev1.PodSpec) {
			s.Volumes = []corev1.Volume{{Name: "v", VolumeSource: corev1.VolumeSource{Ephemeral: &corev1.EphemeralVolumeSource{VolumeClaimTemplate: &corev1.PersistentVolumeClaimTemplate{Spec: claim("", "", change).Spec}}}}}
		})
	}
	want := func(path string) []string {
		return []string{path + ".dataSource: not supported in this cluster; the volume will not be created", path + ".storageClassName: this StorageClass is not available in this cluster; the volume will not be created"}
	}
	set := &appsv1.StatefulSet{Spec: appsv1.StatefulSetSpec{Template: corev1.PodTemplateSpec{Spec: podSpec(nil)}, VolumeClaimTemplates: []corev1.PersistentVolumeClaim{*claim("", "good", good), *claim("", "bad", bad)}}}
	if got := ask(t, h, set); !slices.Equal(got, want("spec.volumeClaimTemplates[1].spec")) {
		t.Errorf("%q", got)
	}
	if got := ask(t, h, &corev1.Pod{Spec: volume(bad)}); !slices.Equal(got, want("spec.volumes[0].ephemeral.volumeClaimTemplate.spec")) {
		t.Errorf("%q", got)
	}
	if got := ask(t, h, &corev1.Pod{Spec: volume(good)}); len(got) != 0 {
		t.Errorf("%q", got)
	}
}

// TestWarningsNeverDeny sends what the handler cannot read. The API server ignores an HTTP error, but not a denial.
func TestWarningsNeverDeny(t *testing.T) {
	h := NewWarnings(testCluster())
	sized := func(size int) []byte {
		return []byte(`{"request":{"uid":"u","object":{"apiVersion":"v1","kind":"Pod","metadata":{"annotations":{"a":"` + strings.Repeat("x", size) + `"}}}}}`)
	}
	if got := post(h, sized(maxWarningBytes-1000)); got.Code != http.StatusOK {
		t.Errorf("an object below the limit: %d", got.Code)
	}
	for name, body := range map[string][]byte{
		"nothing": nil, "no JSON": []byte("x"), "no request": []byte("{}"), "no object": []byte(`{"request":{"uid":"u"}}`),
		"unknown kind": []byte(`{"request":{"uid":"u","object":{"apiVersion":"example.com/v1","kind":"X"}}}`),
		"wrong type":   []byte(`{"request":{"uid":"u","object":{"apiVersion":"v1","kind":"Pod","spec":7}}}`), "too large": sized(maxWarningBytes),
	} {
		if got := post(h, body); got.Code < 400 || strings.Contains(got.Body.String(), "allowed") {
			t.Errorf("%s: %d %s", name, got.Code, got.Body)
		}
	}
	empty := []byte(`{"request":{"uid":"u","object":{"apiVersion":"v1","kind":"ReplicationController"}}}`)
	if got := post(h, empty); got.Code != http.StatusOK {
		t.Errorf("an object without a spec: %d %s", got.Code, got.Body)
	}
	gone, cancel := context.WithCancel(t.Context())
	cancel()
	answer := httptest.NewRecorder()
	h.ServeHTTP(answer, httptest.NewRequestWithContext(gone, http.MethodPost, "/warnings", bytes.NewReader(empty)))
	if answer.Code != http.StatusServiceUnavailable {
		t.Errorf("the caller has gone: %d", answer.Code)
	}
	for range maxReviews {
		h.slots <- struct{}{}
	}
	if got := post(h, empty); got.Code != http.StatusServiceUnavailable {
		t.Errorf("a busy handler: %d", got.Code)
	}
}

// listener collects the warnings of the API server.
type listener struct {
	mu   sync.Mutex
	text []string
}

func (l *listener) HandleWarningHeader(_ int, _, text string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.text = append(l.text, text)
}

func (l *listener) take() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	out := l.text
	l.text = nil
	return out
}

func listening(config *rest.Config) (client.Client, *listener) {
	l := &listener{}
	config = rest.CopyConfig(config)
	config.WarningHandler = l
	return mustClient(config), l
}

const suffix = ".hostNetwork: not allowed; the Pod will not start"

func TestWarningsReachTheDeveloper(t *testing.T) {
	w := newWorld(t)
	developer, heard := listening(virtualConfig)
	create := func(object client.Object) []string {
		t.Helper()
		if err := developer.Create(t.Context(), object); err != nil {
			t.Errorf("%T was refused: %v", object, err)
		}
		t.Cleanup(func() { _ = virtualAPI.Delete(context.Background(), object) })
		return heard.take()
	}

	// Nobody listens at the address of the syncer.
	others := []client.Object{claim(w.namespace, "off", func(s *corev1.PersistentVolumeClaimSpec) { s.StorageClassName = new("absent-class") }), fromBlock(w.namespace, "off"), ingress(w.namespace)}
	stopped := templated(w.namespace, podSpec(hostNetwork))
	for _, object := range others {
		stopped[fmt.Sprintf("%T", object)] = object
	}
	for key, object := range stopped {
		for _, text := range create(object) {
			if strings.Contains(text, "; the ") {
				t.Errorf("%s: a warning without the syncer: %q", key, text)
			}
		}
		w.must(virtualAPI.Delete(t.Context(), object, client.GracePeriodSeconds(0)))
	}

	// Somebody listens and does not answer.
	silent, err := net.Listen("tcp", webhookAddress)
	w.must(err)
	start := time.Now()
	create(&corev1.PodTemplate{ObjectMeta: metav1.ObjectMeta{Namespace: w.namespace, Name: "slow"}, Template: corev1.PodTemplateSpec{Spec: podSpec(hostNetwork)}})
	if took := time.Since(start); took < 2*time.Second || took > 6*time.Second {
		t.Errorf("a silent syncer held the request for %s", took)
	}
	controller, _ := listening(&rest.Config{Host: virtualConfig.Host, TLSClientConfig: virtualConfig.TLSClientConfig, Impersonate: rest.ImpersonationConfig{
		UserName: "system:serviceaccount:kube-system:deployment-controller", Groups: []string{"system:masters"},
	}})
	start = time.Now()
	w.must(controller.Create(t.Context(), &corev1.PodTemplate{ObjectMeta: metav1.ObjectMeta{Namespace: w.namespace, Name: "controller"}, Template: corev1.PodTemplateSpec{Spec: podSpec(nil)}}))
	if took := time.Since(start); took > time.Second {
		t.Errorf("a silent syncer held a controller for %s", took)
	}
	w.must(silent.Close())

	w.serve()
	heard.take()
	for key, object := range templated(w.namespace, podSpec(hostNetwork)) {
		path, kind, _ := strings.Cut(key, "|")
		object.SetName("with-" + object.GetName()) // Some of the first ones are still being deleted.
		if got := create(object); !slices.Contains(got, path+suffix) {
			t.Errorf("%s: %q", kind, got)
		}
	}
	hooks := &admissionv1.ValidatingWebhookConfigurationList{}
	w.must(virtualAPI.List(t.Context(), hooks))
	if len(hooks.Items) != 0 {
		t.Error("the webhook is visible")
	}
}

// TestHandlerAndSyncerNameTheSameFields sends the same objects to both and compares the warnings with the record.
func TestHandlerAndSyncerNameTheSameFields(t *testing.T) {
	w := routedWorld(t)
	w.serve()
	w.routeKind()
	developer, heard := listening(virtualConfig)
	pod := func(name string, change func(*corev1.PodSpec)) client.Object {
		return &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: w.namespace, Name: name}, Spec: podSpec(change)}
	}
	hostPorts := func(s *corev1.PodSpec) {
		s.Containers[0].Ports = []corev1.ContainerPort{{ContainerPort: 80, HostPort: 80}, {ContainerPort: 81, HostPort: 81}}
	}
	objects := []client.Object{
		pod("ports-1", hostPorts), pod("ports-2", hostPorts),
		pod("mixed", func(s *corev1.PodSpec) {
			hostPorts(s)
			s.HostPID = true
			s.NodeSelector = map[string]string{"example.com/" + marker: marker}
			s.Volumes = []corev1.Volume{{Name: "v", VolumeSource: corev1.VolumeSource{HostPath: &corev1.HostPathVolumeSource{Path: "/" + marker}}}}
		}),
		pod("gated", func(s *corev1.PodSpec) {
			s.HostIPC, s.SchedulingGates = true, []corev1.PodSchedulingGate{{Name: "example.com/wait"}}
		}),
		pod("good", nil),
		claim(w.namespace, "class", func(s *corev1.PersistentVolumeClaimSpec) { s.StorageClassName = new(marker) }),
		claim(w.namespace, "good", func(s *corev1.PersistentVolumeClaimSpec) { s.StorageClassName = new("fast") }),
		fromBlock(w.namespace, "block"),
		route(w.namespace, "taken", "other."+routeDomain), route(w.namespace, "good", w.Name+"."+routeDomain),
	}
	want := map[string]int{}
	for _, object := range objects {
		w.must(developer.Create(t.Context(), object))
		seen := map[string]bool{}
		for _, text := range heard.take() {
			if path, reason, _ := strings.Cut(text, ": "); strings.Contains(reason, "; the ") {
				seen[translate.AnyIndex(path)] = true
			}
		}
		if object.GetName() == "gated" {
			if !seen["spec.hostIPC"] {
				t.Errorf("no warning for a Pod with a gate: %v", seen)
			}
			continue // The syncer looks at it later.
		}
		for path := range seen {
			want[strings.TrimPrefix(fmt.Sprintf("%T", object), "*v1.")+" "+path]++
		}
	}
	if len(want) != 7 {
		t.Errorf("warnings %v", want)
	}
	w.eventually("the good Pod and claim are accepted, the others refused", func() bool {
		return w.hostPod("good") != nil && condition(w.virtualPod("mixed"), corev1.PodScheduled).Reason == reasonRejected
	})
	message := condition(w.virtualPod("mixed"), corev1.PodScheduled).Message
	for _, path := range []string{"spec.hostPID", "spec.containers[0].ports[1].hostPort", "spec.volumes[0].hostPath", "spec.nodeSelector["} {
		if !strings.Contains(message, path) {
			t.Errorf("the syncer does not name %s: %s", path, message)
		}
	}

	w.stop()
	w.start() // The first thing that a syncer does is to check its record and to report.
	w.eventually("the record has the same fields", func() bool {
		state := &corev1.ConfigMap{}
		w.must(w.host.Get(context.Background(), client.ObjectKey{Namespace: names.SystemNamespace(w.Name), Name: names.StateConfigMap}, state))
		got := map[string]int{}
		for _, line := range strings.Split(state.Data[names.StateRefused], "\n") {
			kind, path, count := "", "", 0
			_, _ = fmt.Sscan(line, &kind, &count, &path)
			if !translate.IsReportedField(kind, path) {
				return false
			}
			got[kind+" "+path] = count
		}
		return fmt.Sprint(got) == fmt.Sprint(want)
	})
}
