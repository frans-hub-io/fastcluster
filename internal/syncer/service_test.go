// Copyright The FastCluster Authors.
// SPDX-License-Identifier: Apache-2.0

package syncer

import (
	"context"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	reviewv1 "k8s.io/api/admission/v1"
	admissionv1 "k8s.io/api/admissionregistration/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/discovery"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	"github.com/frans-hub-io/fastcluster/internal/controlplane"
	"github.com/frans-hub-io/fastcluster/internal/names"
	"github.com/frans-hub-io/fastcluster/internal/testenv"
	"github.com/frans-hub-io/fastcluster/internal/translate"
)

func (w *world) service(name string, change func(*corev1.Service)) *corev1.Service {
	s := &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{Namespace: w.namespace, Name: name},
		Spec:       corev1.ServiceSpec{Selector: map[string]string{"app": "web"}, Ports: []corev1.ServicePort{{Port: 80}}},
	}
	if change != nil {
		change(s)
	}
	return s
}

func (w *world) virtualService(name string) *corev1.Service {
	s := &corev1.Service{}
	if w.virtual.Get(context.Background(), client.ObjectKey{Namespace: w.namespace, Name: name}, s) != nil {
		return nil
	}
	return s
}

func (w *world) hostService(name string) *corev1.Service {
	hosts, err := hostServices(context.Background(), w.host, w.Cluster, w.namespace, name)
	if err != nil || len(hosts) == 0 {
		return nil
	}
	return hosts[0]
}

// serve waits until the webhook answers.
func (w *world) serve() {
	w.Helper()
	w.start()
	w.eventually("the webhook answers", func() bool {
		err := w.virtual.Create(context.Background(), w.service("probe", nil))
		return err == nil || apierrors.IsAlreadyExists(err)
	})
}

func (w *world) confirmed(name string) *corev1.Service {
	w.Helper()
	w.eventually(name+" is confirmed", func() bool {
		v, h := w.virtualService(name), w.hostService(name)
		return v != nil && h != nil && h.Annotations[translate.AnnotationUID] == string(v.UID) && h.Annotations[AnnotationPending] == ""
	})
	return w.virtualService(name)
}

func TestServiceLifecycle(t *testing.T) {
	w := newWorld(t)
	if err := w.virtual.Create(t.Context(), w.service("early", nil)); err == nil {
		t.Error("a Service was created without the syncer")
	}
	w.serve()
	w.must(w.virtual.Create(t.Context(), w.service("web", func(s *corev1.Service) { s.Spec.Type = corev1.ServiceTypeNodePort })))
	v := w.confirmed("web")
	h := w.hostService("web")
	if v.Spec.ClusterIP == "" || v.Spec.ClusterIP != h.Spec.ClusterIP || !slices.Contains(v.Finalizers, Finalizer) {
		t.Errorf("addresses %q and %q, finalizers %v", v.Spec.ClusterIP, h.Spec.ClusterIP, v.Finalizers)
	}
	if h.Spec.Type != corev1.ServiceTypeClusterIP || h.Spec.Ports[0].NodePort != 0 {
		t.Errorf("host Service %+v", h.Spec)
	}
	if h.Spec.Selector[translate.LabelKey("app")] != "web" || h.Spec.Selector[translate.LabelNamespace] != translate.NamespaceHash(w.namespace) || h.Spec.Selector["app"] != "" {
		t.Errorf("host selector %v", h.Spec.Selector)
	}
	if err := w.virtual.Create(t.Context(), w.service("web", nil)); !apierrors.IsAlreadyExists(err) {
		t.Errorf("second create: %v", err)
	}
	if again := w.hostService("web"); again.ResourceVersion != h.ResourceVersion {
		t.Error("a refused create changed the host Service")
	}

	v.Spec.Ports[0].Port = 81
	w.must(w.virtual.Update(t.Context(), v))
	w.eventually("the port follows", func() bool { return w.hostService("web").Spec.Ports[0].Port == 81 })

	w.pod("client", func(p *corev1.Pod) {})
	w.eventually("the Pod is on the host", func() bool { return w.hostPod("client") != nil })
	links := &corev1.ConfigMap{}
	w.must(w.host.Get(t.Context(), client.ObjectKey{Namespace: w.workload(), Name: translate.ServiceLinksName(w.namespace)}, links))
	if links.Data["WEB_SERVICE_HOST"] != v.Spec.ClusterIP {
		t.Errorf("service links %v", links.Data)
	}

	w.must(w.virtual.Delete(t.Context(), w.virtualService("web")))
	w.eventually("the Service is gone on both sides", func() bool { return w.virtualService("web") == nil && w.hostService("web") == nil })
}

func TestServiceVariants(t *testing.T) {
	w := newWorld(t)
	w.serve()
	generated := w.service("", func(s *corev1.Service) { s.GenerateName = "gen-" })
	w.must(w.virtual.Create(t.Context(), generated))
	if !strings.HasPrefix(generated.Name, "gen-") {
		t.Errorf("generated name %q", generated.Name)
	}
	w.confirmed(generated.Name)

	w.must(w.virtual.Create(t.Context(), w.service("headless", func(s *corev1.Service) { s.Spec.ClusterIP = corev1.ClusterIPNone })))
	external := w.service("external", func(s *corev1.Service) {
		s.Spec = corev1.ServiceSpec{Type: corev1.ServiceTypeExternalName, ExternalName: "example.com"}
	})
	w.must(w.virtual.Create(t.Context(), external))
	w.must(w.virtual.Create(t.Context(), w.service("dry", nil), client.DryRunAll))
	time.Sleep(300 * time.Millisecond)
	for _, name := range []string{"headless", "external", "dry"} {
		if w.hostService(name) != nil {
			t.Errorf("%s has a host Service", name)
		}
	}
	if err := w.virtual.Create(t.Context(), w.service("fixed", func(s *corev1.Service) { s.Spec.ClusterIP = "10.0.0.77" })); !apierrors.IsInvalid(err) {
		t.Errorf("a chosen address: %v", err)
	}

	external.Spec.Type, external.Spec.ExternalName, external.Spec.Ports = corev1.ServiceTypeClusterIP, "", []corev1.ServicePort{{Port: 80}}
	w.must(w.virtual.Update(t.Context(), external))
	back := w.confirmed("external")
	back.Spec.Type, back.Spec.ExternalName, back.Spec.ClusterIP, back.Spec.ClusterIPs = corev1.ServiceTypeExternalName, "example.com", "", nil
	w.must(w.virtual.Update(t.Context(), back))
	w.eventually("ExternalName gives the address back", func() bool {
		v := w.virtualService("external")
		return w.hostService("external") == nil && len(v.Finalizers) == 0
	})
}

func TestServiceThatTheHostRefuses(t *testing.T) {
	w := newWorld(t)
	w.serve()
	w.must(w.virtual.Create(t.Context(), w.service("web", nil)))
	v := w.confirmed("web")
	v.Spec.Ports = nil
	for i := range int32(1001) {
		v.Spec.Ports = append(v.Spec.Ports, corev1.ServicePort{Name: fmt.Sprintf("p%d", i), Port: 1000 + i})
	}
	w.must(w.virtual.Update(t.Context(), v))
	w.eventually("the refusal is reported", func() bool { return w.hasEvent(reasonRejected, "refused by a host policy") })
	if ports := w.hostService("web").Spec.Ports; len(ports) != 1 {
		t.Errorf("%d ports on the host", len(ports))
	}
	v = w.virtualService("web")
	v.Spec.Ports = v.Spec.Ports[:1000]
	w.must(w.virtual.Update(t.Context(), v))
	w.eventually("the ports follow", func() bool { return len(w.hostService("web").Spec.Ports) == 1000 })
}

func TestParallelServices(t *testing.T) {
	w := newWorld(t)
	w.serve()
	var wg sync.WaitGroup
	for i := range 60 {
		wg.Go(func() {
			// Two requests race for each name.
			err := w.virtual.Create(context.Background(), w.service(fmt.Sprintf("s-%d", i/2), nil))
			if err != nil && !apierrors.IsAlreadyExists(err) {
				t.Errorf("%d: %v", i, err)
			}
		})
	}
	wg.Wait()
	for i := range 30 {
		name := fmt.Sprintf("s-%d", i)
		if v := w.confirmed(name); v.Spec.ClusterIP != w.hostService(name).Spec.ClusterIP {
			t.Errorf("%s: addresses differ", name)
		}
	}
}

// lateReader answers the first read of a Service and only then lets another request finish.
type lateReader struct {
	client.Reader
	once   sync.Once
	finish func()
}

func (r *lateReader) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	err := r.Reader.Get(ctx, key, obj, opts...)
	if _, ok := obj.(*corev1.Service); ok {
		r.once.Do(r.finish)
	}
	return err
}

// TestServiceStoredDuringTheReview is the order in which the slower of two requests reads the virtual API before the
// first Service is stored, and the host after that Service is confirmed.
func TestServiceStoredDuringTheReview(t *testing.T) {
	w := newWorld(t)
	w.serve()
	host := mustClient(testenv.As(hostConfig, names.SystemNamespace(w.Name), names.ComponentSyncer))
	reader := &lateReader{Reader: mustClient(asSyncer(virtualConfig)), finish: func() {
		w.must(w.virtual.Create(t.Context(), w.service("web", nil)))
		w.confirmed("web")
	}}
	guard := &Guard{Cluster: w.Cluster}
	guard.checked.Store(true)
	guard.healthy.Store(true)
	hook := &ServiceWebhook{Cluster: w.Cluster, Host: Side{Client: host, Live: host}, Virtual: Side{Live: reader}, Guard: guard, Now: time.Now}
	raw, err := json.Marshal(w.service("web", nil))
	w.must(err)
	response := hook.Handle(t.Context(), admission.Request{AdmissionRequest: reviewv1.AdmissionRequest{
		Resource: metav1.GroupVersionResource{Version: "v1", Resource: "services"}, Operation: reviewv1.Create,
		Namespace: w.namespace, Name: "web", Object: runtime.RawExtension{Raw: raw},
	}})
	if response.Allowed || response.Result.Reason != metav1.StatusReasonAlreadyExists {
		t.Errorf("want AlreadyExists, got %+v", response.Result)
	}
}

// TestReservationUnderTheOtherName leaves a reservation of a Service with a selector and creates one without.
func TestReservationUnderTheOtherName(t *testing.T) {
	w := newWorld(t)
	w.serve()
	w.stop()
	left, _ := translate.Service(w.service("web", nil), w.options())
	delete(left.Annotations, translate.AnnotationUID)
	left.Annotations[AnnotationPending] = time.Now().Add(-pendingLimit + 10*time.Second).UTC().Format(time.RFC3339)
	w.must(w.host.Create(t.Context(), left))
	w.start()
	w.eventually("the Service is created", func() bool {
		err := w.virtual.Create(context.Background(), w.service("web", func(s *corev1.Service) { s.Spec.Selector = nil }))
		return err == nil || apierrors.IsAlreadyExists(err)
	})
	w.eventually("only the right host Service is left", func() bool {
		hosts, err := hostServices(context.Background(), w.host, w.Cluster, w.namespace, "web")
		return err == nil && len(hosts) == 1 && translate.TakesSlices(hosts[0]) && hosts[0].Spec.ClusterIP == w.virtualService("web").Spec.ClusterIP && !pending(hosts[0])
	})
	if err := w.virtual.Create(t.Context(), w.service("web", nil)); !apierrors.IsAlreadyExists(err) {
		t.Errorf("a second create with a selector: %v", err)
	}
	if hosts, _ := hostServices(t.Context(), w.host, w.Cluster, w.namespace, "web"); len(hosts) != 1 {
		t.Errorf("%d host Services after a refused create", len(hosts))
	}
}

func TestAddressChangedByAnotherWebhookAndLostHostService(t *testing.T) {
	w := newWorld(t)
	w.serve()
	w.must(w.virtual.Create(t.Context(), w.service("web", nil)))
	v := w.confirmed("web")
	w.must(w.host.Delete(t.Context(), w.hostService("web")))
	w.eventually("the host Service returns with the same address", func() bool {
		h := w.hostService("web")
		return h != nil && h.Spec.ClusterIP == v.Spec.ClusterIP
	})

	// A database that lost the Service does not free it, and the name is refused.
	w.confirmed("web")
	w.stop()
	v = w.virtualService("web")
	v.Finalizers = nil
	w.must(w.virtual.Update(t.Context(), v))
	w.must(w.virtual.Delete(t.Context(), v))
	w.start()
	w.eventually("a held name is refused", func() bool {
		err := w.virtual.Create(context.Background(), w.service("web", nil))
		return apierrors.IsConflict(err) && strings.Contains(err.Error(), "administrator")
	})
	if w.hostService("web") == nil {
		t.Error("the held Service was deleted")
	}
}

func TestStaticPolicies(t *testing.T) {
	w := newWorld(t)
	w.serve()
	hooks := &admissionv1.MutatingWebhookConfigurationList{}
	w.must(w.virtual.List(t.Context(), hooks))
	if len(hooks.Items) != 0 {
		t.Error("the webhook is visible")
	}

	groups, err := discovery.NewDiscoveryClientForConfigOrDie(virtualConfig).ServerGroups()
	w.must(err)
	for _, g := range groups.Groups {
		if g.Name != routeKind.Group && !slices.Contains(controlplane.BuiltinGroups, g.Name) {
			t.Errorf("the API group %q is not in BuiltinGroups", g.Name)
		}
	}
	redirect := func(group string) error {
		return w.virtual.Create(t.Context(), &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "apiregistration.k8s.io/v1", "kind": "APIService", "metadata": map[string]any{"name": "v9." + group},
			"spec": map[string]any{
				"group": group, "version": "v9", "groupPriorityMinimum": int64(100), "versionPriority": int64(10), "insecureSkipTLSVerify": true,
				"service": map[string]any{"namespace": "default", "name": "x"},
			},
		}})
	}
	if err := redirect("apps"); err == nil || !strings.Contains(err.Error(), "built-in API groups") {
		t.Errorf("a built-in group was redirected: %v", err)
	}
	w.must(redirect("metrics.example.com"))

	cpu := func(value string) corev1.ResourceList {
		return corev1.ResourceList{corev1.ResourceCPU: resource.MustParse(value)}
	}
	resized := w.pod("web", func(p *corev1.Pod) { p.Spec.Containers[0].Resources.Requests = cpu("1") })
	resized.Spec.Containers[0].Resources.Requests = cpu("2")
	if err := w.virtual.SubResource("resize").Update(t.Context(), resized); !apierrors.IsForbidden(err) || !strings.Contains(err.Error(), "resources of a running Pod") {
		t.Errorf("a resize was not refused: %v", err)
	}
	w.run("web")
	w.must(w.virtual.Delete(t.Context(), w.virtualPod("web")))
	p := w.virtualPod("web")
	p.Finalizers = nil
	if err := w.virtual.Update(t.Context(), p); err == nil || !strings.Contains(err.Error(), "counterpart on the host") {
		t.Errorf("the finalizer of a deleting Pod was removed: %v", err)
	}
	w.kubeletStop("web")
}

// webhook installs a webhook of the developer for a resource.
func (w *world) webhook(name, url string, ca []byte, resource string) {
	w.Helper()
	hook := &admissionv1.MutatingWebhookConfiguration{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Webhooks: []admissionv1.MutatingWebhook{{
			Name: name + ".example.com", AdmissionReviewVersions: []string{"v1"}, SideEffects: new(admissionv1.SideEffectClassNone),
			FailurePolicy: new(admissionv1.Ignore), TimeoutSeconds: new(int32(5)),
			ClientConfig:      admissionv1.WebhookClientConfig{URL: &url, CABundle: ca},
			NamespaceSelector: &metav1.LabelSelector{MatchLabels: map[string]string{corev1.LabelMetadataName: w.namespace}},
			Rules: []admissionv1.RuleWithOperations{{
				Operations: []admissionv1.OperationType{admissionv1.Create},
				Rule:       admissionv1.Rule{APIGroups: []string{""}, APIVersions: []string{"v1"}, Resources: []string{resource}},
			}},
		}},
	}
	w.must(w.virtual.Create(w.Context(), hook))
	w.Cleanup(func() { _ = w.virtual.Delete(context.Background(), hook) })
	time.Sleep(time.Second) // The API server reads new configurations from a cache.
}

func TestWebhooksOfTheDeveloper(t *testing.T) {
	w := newWorld(t)
	w.serve()
	ca, err := os.ReadFile(filepath.Join(serverDir, "serving-ca.crt"))
	w.must(err)
	count := func() int {
		list := &corev1.ServiceList{}
		w.must(w.host.List(t.Context(), list, client.InNamespace(w.workload())))
		return len(list.Items)
	}
	before := count()
	w.webhook("ours", "https://"+webhookAddress+"/services", ca, "configmaps")
	err = w.virtual.Create(t.Context(), &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: w.namespace, Name: "x"}})
	if err == nil || !strings.Contains(err.Error(), "unexpected request") {
		t.Errorf("a request for another resource: %v", err)
	}
	if got := count(); got != before {
		t.Errorf("a webhook of the developer created %d host Services", got-before)
	}

	// The address is in the part of the range that a server does not give out by itself.
	server := httptest.NewTLSServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		review := &reviewv1.AdmissionReview{}
		_ = json.NewDecoder(r.Body).Decode(review)
		review.Response = &reviewv1.AdmissionResponse{UID: review.Request.UID, Allowed: true, PatchType: new(reviewv1.PatchTypeJSONPatch),
			Patch: []byte(`[{"op":"replace","path":"/spec/clusterIP","value":"10.0.0.9"},{"op":"replace","path":"/spec/clusterIPs","value":["10.0.0.9"]}]`)}
		rw.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(rw).Encode(review)
	}))
	defer server.Close()
	w.webhook("address", server.URL, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw}), "services")
	w.must(w.virtual.Create(t.Context(), w.service("moved", nil)))
	if got := w.virtualService("moved").Spec.ClusterIP; got != "10.0.0.9" {
		t.Fatalf("the webhook of the test had no effect: %s", got)
	}
	w.eventually("the conflict is reported", func() bool { return w.hasEvent(reasonAddress, "changed the address") })
	if h := w.hostService("moved"); h == nil || h.Annotations[AnnotationPending] == "" {
		t.Error("the host Service was confirmed or removed")
	}
	w.must(w.virtual.Delete(t.Context(), w.virtualService("moved")))
	w.eventually("the Service can be deleted", func() bool { return w.virtualService("moved") == nil })
}

func TestServicesInDefault(t *testing.T) {
	w := newWorld(t)
	kubernetes := &corev1.Service{}
	key := client.ObjectKey{Namespace: "default", Name: "kubernetes"}
	w.must(w.virtual.Get(t.Context(), key, kubernetes))
	w.must(w.virtual.Delete(t.Context(), kubernetes))
	// The API server does this at its start, when the syncer does not run yet.
	fresh := &corev1.Service{ObjectMeta: metav1.ObjectMeta{Namespace: key.Namespace, Name: key.Name, Labels: kubernetes.Labels}, Spec: corev1.ServiceSpec{
		ClusterIP: kubernetes.Spec.ClusterIP, Ports: kubernetes.Spec.Ports,
	}}
	w.must(client.IgnoreAlreadyExists(w.virtual.Create(t.Context(), fresh)))

	w.serve()
	generated := &corev1.Service{ObjectMeta: metav1.ObjectMeta{Namespace: "default", GenerateName: "kubernetes-"}, Spec: corev1.ServiceSpec{Ports: []corev1.ServicePort{{Port: 80}}}}
	w.must(w.virtual.Create(t.Context(), generated))
	host := &corev1.Service{}
	w.must(w.host.Get(t.Context(), client.ObjectKey{Namespace: w.workload(), Name: translate.ServiceName("default", generated.Name, false)}, host))
	if host.Spec.ClusterIP != generated.Spec.ClusterIP {
		t.Error("addresses differ")
	}
	w.must(w.virtual.Delete(t.Context(), generated))
	w.eventually("it is gone", func() bool {
		return apierrors.IsNotFound(w.virtual.Get(context.Background(), client.ObjectKeyFromObject(generated), &corev1.Service{}))
	})
	if w.host.Get(t.Context(), client.ObjectKey{Namespace: w.workload(), Name: translate.ServiceName("default", "kubernetes", false)}, host) == nil {
		t.Error("default/kubernetes has a host Service")
	}
}
