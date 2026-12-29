// Copyright The FastCluster Authors.
// SPDX-License-Identifier: Apache-2.0

package syncer

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	admissionv1 "k8s.io/api/admissionregistration/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/discovery"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/frans-hub-io/fastcluster/internal/controlplane"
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
	s := &corev1.Service{}
	if w.host.Get(context.Background(), client.ObjectKey{Namespace: w.workload(), Name: translate.HostName(w.namespace, name)}, s) != nil {
		return nil
	}
	return s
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
		if !slices.Contains(controlplane.BuiltinGroups, g.Name) {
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

	w.pod("web", nil)
	w.run("web")
	w.must(w.virtual.Delete(t.Context(), w.virtualPod("web")))
	p := w.virtualPod("web")
	p.Finalizers = nil
	if err := w.virtual.Update(t.Context(), p); err == nil || !strings.Contains(err.Error(), "counterpart on the host") {
		t.Errorf("the finalizer of a deleting Pod was removed: %v", err)
	}
	w.kubeletStop("web")
}
