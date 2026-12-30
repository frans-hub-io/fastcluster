// Copyright The FastCluster Authors.
// SPDX-License-Identifier: Apache-2.0

package syncer

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	"github.com/frans-hub-io/fastcluster/api/v1alpha1"
	"github.com/frans-hub-io/fastcluster/internal/controlplane"
	"github.com/frans-hub-io/fastcluster/internal/names"
	"github.com/frans-hub-io/fastcluster/internal/translate"
)

const (
	routeDomain = "apps.example.com"
	routeCRD    = "httproutes.gateway.networking.k8s.io"
)

// routedWorld is a world whose applications get addresses.
func routedWorld(t *testing.T) *world {
	w := newWorld(t)
	w.useGateway("gateways/public/https", "gateways/app=proxy,tier in (edge,front)")
	t.Cleanup(func() {
		w.stop()
		_ = virtualAPI.DeleteAllOf(context.Background(), newVirtualRoute(), client.InNamespace(w.namespace))
	})
	return w
}

// useGateway does what the operator does when an administrator names a Gateway.
func (w *world) useGateway(listener, pods string) {
	w.Helper()
	gateway, err := controlplane.ParseGateway(listener, routeDomain, pods)
	w.must(err)
	vc := &v1alpha1.VirtualCluster{ObjectMeta: metav1.ObjectMeta{Name: w.Name}, Spec: v1alpha1.VirtualClusterSpec{Routing: v1alpha1.Routing{Gateway: v1alpha1.RoutingShared}}}
	settings := controlplane.Settings{AppGateway: gateway}
	for _, ns := range controlplane.Namespaces(vc, settings, w.Egress) {
		if ns.Name == w.workload() {
			w.annotate(ns.Annotations)
		}
	}
	w.AppGateway, w.AppDomain, w.GatewayPods = &gateway.Listener, gateway.Domain, controlplane.GatewayPeer(vc, settings)
}

func (w *world) annotate(annotations map[string]string) {
	w.Helper()
	ns := &corev1.Namespace{}
	w.must(hostAPI.Get(w.Context(), client.ObjectKey{Name: w.workload()}, ns))
	for key, value := range annotations {
		metav1.SetMetaDataAnnotation(&ns.ObjectMeta, key, value)
	}
	w.must(hostAPI.Update(w.Context(), ns))
}

// routeKind installs HTTPRoute as the operator does. The first test that uses it has a syncer that runs already.
func (w *world) routeKind() {
	w.Helper()
	crd, err := controlplane.RouteCRD()
	w.must(err)
	w.must(client.IgnoreAlreadyExists(virtualAPI.Create(w.Context(), crd.DeepCopy())))
	w.eventually("the kind is served", func() bool {
		return virtualAPI.List(context.Background(), &gatewayv1.HTTPRouteList{}) == nil
	})
}

func route(namespace, name, hostname string) *gatewayv1.HTTPRoute {
	ref := gatewayv1.HTTPBackendRef{}
	ref.Name, ref.Port = "web", new(gatewayv1.PortNumber(80))
	return &gatewayv1.HTTPRoute{
		ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name},
		Spec: gatewayv1.HTTPRouteSpec{
			CommonRouteSpec: gatewayv1.CommonRouteSpec{ParentRefs: []gatewayv1.ParentReference{{Namespace: new(gatewayv1.Namespace("fastcluster")), Name: "shared"}}},
			Hostnames:       []gatewayv1.Hostname{gatewayv1.Hostname(hostname)},
			Rules:           []gatewayv1.HTTPRouteRule{{BackendRefs: []gatewayv1.HTTPBackendRef{ref}}},
		},
	}
}

func (w *world) hostname(label string) string { return label + "--" + w.Name + "." + routeDomain }

func (w *world) hostRoute(name string) *gatewayv1.HTTPRoute {
	r := &gatewayv1.HTTPRoute{}
	if !w.onHost(name, r) {
		return nil
	}
	return r
}

func (w *world) virtualRoute(name string) *gatewayv1.HTTPRoute {
	r := &gatewayv1.HTTPRoute{}
	if w.virtual.Get(context.Background(), client.ObjectKey{Namespace: w.namespace, Name: name}, r) != nil {
		return nil
	}
	return r
}

// says reports whether the syncer has given the route this condition for its present form.
func (w *world) says(name string, kind gatewayv1.RouteConditionType, status metav1.ConditionStatus, reason string) bool {
	r := w.virtualRoute(name)
	if r == nil {
		return false
	}
	for _, p := range r.Status.Parents {
		if c := meta.FindStatusCondition(p.Conditions, string(kind)); p.ControllerName == RouteController && c != nil {
			return c.Status == status && c.Reason == reason && c.ObservedGeneration == r.Generation
		}
	}
	return false
}

func (w *world) changeRoute(name string, change func(*gatewayv1.HTTPRoute)) {
	w.Helper()
	r := w.virtualRoute(name)
	before := r.DeepCopy()
	change(r)
	w.must(w.virtual.Patch(w.Context(), r, client.MergeFrom(before)))
}

// gatewaySays plays the host Gateway.
func (w *world) gatewaySays(name string, conditions ...metav1.Condition) {
	w.Helper()
	r := w.hostRoute(name)
	for i := range conditions {
		conditions[i].ObservedGeneration, conditions[i].LastTransitionTime = r.Generation, metav1.Now()
	}
	r.Status.Parents = []gatewayv1.RouteParentStatus{{ParentRef: r.Spec.ParentRefs[0], ControllerName: "example.com/gateway", Conditions: conditions}}
	w.must(w.host.Status().Update(w.Context(), r))
}

func TestRouteLifecycle(t *testing.T) {
	w := routedWorld(t)
	w.serve()
	w.routeKind()
	w.must(w.virtual.Create(t.Context(), route(w.namespace, "web", w.hostname("web"))))
	w.eventually("the backend is missing", func() bool {
		return w.says("web", gatewayv1.RouteConditionResolvedRefs, metav1.ConditionFalse, "BackendNotFound")
	})
	w.must(w.virtual.Create(t.Context(), w.service("web", nil)))
	w.eventually("the Gateway has not answered", func() bool {
		return w.says("web", gatewayv1.RouteConditionAccepted, metav1.ConditionUnknown, "Pending")
	})
	host := w.hostRoute("web")
	if ref := host.Spec.Rules[0].BackendRefs[0]; string(ref.Name) != w.hostService("web").Name || ref.Namespace != nil {
		t.Errorf("backend %+v", ref)
	}
	if p := host.Spec.ParentRefs; len(p) != 1 || p[0].Name != "public" || *p[0].Namespace != "gateways" || *p[0].SectionName != "https" {
		t.Errorf("parents %+v", p)
	}

	w.gatewaySays("web", metav1.Condition{Type: "Accepted", Status: "True", Reason: "Accepted", Message: "secret words"},
		metav1.Condition{Type: "ResolvedRefs", Status: "True", Reason: "ResolvedRefs"})
	w.eventually("the route is accepted", func() bool {
		return w.says("web", gatewayv1.RouteConditionAccepted, metav1.ConditionTrue, "Accepted") &&
			w.says("web", gatewayv1.RouteConditionResolvedRefs, metav1.ConditionTrue, "ResolvedRefs")
	})
	w.gatewaySays("web", metav1.Condition{Type: "Accepted", Status: "False", Reason: "SecretReason", Message: "secret words"})
	w.eventually("an unknown reason is hidden", func() bool {
		return w.says("web", gatewayv1.RouteConditionAccepted, metav1.ConditionFalse, reasonRefusedByHost)
	})
	if text := fmt.Sprint(w.virtualRoute("web").Status); strings.Contains(strings.ToLower(text), "secret") || strings.Contains(text, "gateways") {
		t.Errorf("the status shows the host: %s", text)
	}

	// Another controller of the developer keeps its entry.
	virtual := w.virtualRoute("web")
	other := gatewayv1.RouteParentStatus{ParentRef: gatewayv1.ParentReference{Name: "own"}, ControllerName: "example.com/own",
		Conditions: []metav1.Condition{{Type: "Accepted", Status: "True", Reason: "Accepted", LastTransitionTime: metav1.Now()}}}
	virtual.Status.Parents = append([]gatewayv1.RouteParentStatus{other}, virtual.Status.Parents...)
	w.must(w.virtual.Status().Update(t.Context(), virtual))

	w.changeRoute("web", func(r *gatewayv1.HTTPRoute) {
		r.Spec.Hostnames = append(r.Spec.Hostnames, gatewayv1.Hostname(w.Name+"."+routeDomain))
	})
	w.eventually("the change is on the host", func() bool { return len(w.hostRoute("web").Spec.Hostnames) == 2 })
	w.eventually("an old answer of the Gateway is not used", func() bool {
		return w.says("web", gatewayv1.RouteConditionAccepted, metav1.ConditionUnknown, "Pending")
	})
	if parents := w.virtualRoute("web").Status.Parents; len(parents) != 2 || parents[0].ControllerName != "example.com/own" || len(parents[0].Conditions) != 1 {
		t.Errorf("status %+v", parents)
	}

	writes := len(w.hostWrites(""))
	version := w.virtualRoute("web").ResourceVersion
	w.stop()
	w.start()
	time.Sleep(2 * time.Second)
	if got := w.hostWrites("")[writes:]; slices.ContainsFunc(got, func(v string) bool { return strings.Contains(v, "HTTPRoute") }) {
		t.Errorf("writes for a settled route: %v", got)
	}
	if got := w.virtualRoute("web").ResourceVersion; got != version {
		t.Error("the status of a settled route was written")
	}

	w.must(w.virtual.Delete(t.Context(), w.virtualRoute("web")))
	w.eventually("the address is gone", func() bool { return w.hostRoute("web") == nil })
}

func TestRefusedRouteLosesItsAddress(t *testing.T) {
	w := routedWorld(t)
	w.serve()
	w.routeKind()
	w.must(w.virtual.Create(t.Context(), w.service("web", nil)))
	w.confirmed("web")
	w.must(w.virtual.Create(t.Context(), route(w.namespace, "taken", "web--other."+routeDomain)))
	w.eventually("the name of another cluster is refused", func() bool {
		return w.says("taken", gatewayv1.RouteConditionAccepted, metav1.ConditionFalse, "UnsupportedValue") && w.hasEvent(reasonRoute, "spec.hostnames[0]")
	})
	w.must(w.virtual.Create(t.Context(), route(w.namespace, "web", w.hostname("web"))))
	w.eventually("the route is on the host", func() bool { return w.hostRoute("web") != nil })
	if w.hostRoute("taken") != nil {
		t.Error("the refused route is on the host")
	}
	w.changeRoute("web", func(r *gatewayv1.HTTPRoute) { r.Spec.Hostnames[0] = "web--other." + routeDomain })
	w.eventually("the old address is gone too", func() bool { return w.hostRoute("web") == nil })
	w.changeRoute("web", func(r *gatewayv1.HTTPRoute) { r.Spec.ParentRefs[0].Name = "own" })
	w.eventually("the status of a route for another Gateway is empty", func() bool { return len(w.virtualRoute("web").Status.Parents) == 0 })
}

// TestTheGatewayNeverUsesCopiedAddresses follows a Service whose endpoints come from the developer, then from the host, and
// from nobody. The host Service that the route names never has a copied slice.
func TestTheGatewayNeverUsesCopiedAddresses(t *testing.T) {
	w := routedWorld(t)
	w.serve()
	w.routeKind()
	w.pod("db", nil)
	w.run("db") // Its address is 198.51.100.77.
	setSelector := func(selector map[string]string) {
		t.Helper()
		s := w.virtualService("web")
		before := s.DeepCopy()
		s.Spec.Selector = selector
		w.must(w.virtual.Patch(t.Context(), s, client.MergeFrom(before)))
	}
	unusable := func(when string) {
		t.Helper()
		w.eventually(when+" the route has no backend", func() bool {
			return w.says("web", gatewayv1.RouteConditionResolvedRefs, metav1.ConditionFalse, "BackendNotFound")
		})
		backend := string(w.hostRoute("web").Spec.Rules[0].BackendRefs[0].Name)
		slices := &discoveryv1.EndpointSliceList{}
		w.must(w.host.List(t.Context(), slices, client.InNamespace(w.workload()), client.MatchingLabels{discoveryv1.LabelServiceName: backend}))
		if len(slices.Items) != 0 || strings.HasPrefix(backend, translate.UnselectedPrefix) {
			t.Errorf("%s the Gateway would use %s with %v", when, backend, slices.Items)
		}
	}

	w.must(w.virtual.Create(t.Context(), w.service("web", func(s *corev1.Service) { s.Spec.Selector = nil })))
	w.confirmed("web")
	w.must(w.virtual.Create(t.Context(), w.slice("web")))
	w.eventually("the slice is on the host", func() bool { return len(w.addresses("web-1")) == 1 })
	w.must(w.virtual.Create(t.Context(), route(w.namespace, "web", w.hostname("web"))))
	w.eventually("the route is on the host", func() bool { return w.hostRoute("web") != nil })
	unusable("without a selector")
	setSelector(map[string]string{"app": "web"})
	w.eventually("the slice goes", func() bool { return !w.onHost("web-1", &discoveryv1.EndpointSlice{}) })
	unusable("with a later selector")

	w.must(w.virtual.Delete(t.Context(), w.virtualService("web")))
	w.eventually("the Service is gone", func() bool { return w.virtualService("web") == nil && w.hostService("web") == nil })
	w.must(w.virtual.Create(t.Context(), w.service("web", nil)))
	w.confirmed("web")
	w.eventually("the route has its backend", func() bool {
		return w.says("web", gatewayv1.RouteConditionAccepted, metav1.ConditionUnknown, "Pending") && !w.says("web", gatewayv1.RouteConditionResolvedRefs, metav1.ConditionFalse, "BackendNotFound")
	})
	if string(w.hostRoute("web").Spec.Rules[0].BackendRefs[0].Name) != w.hostService("web").Name {
		t.Error("the route names another Service")
	}
	setSelector(nil)
	w.eventually("the Service is reported", func() bool { return w.hasEvent(reasonSelector, "created with a selector") })
	w.sliceStaysAway("web-1")
	unusable("with a lost selector")
}

func TestBackendsWithoutAnAddress(t *testing.T) {
	w := routedWorld(t)
	w.serve()
	w.routeKind()
	for name, change := range map[string]func(*corev1.Service){
		"headless": func(s *corev1.Service) { s.Spec.ClusterIP = corev1.ClusterIPNone },
		"external": func(s *corev1.Service) {
			s.Spec = corev1.ServiceSpec{Type: corev1.ServiceTypeExternalName, ExternalName: "metadata.example.com"}
		},
	} {
		w.must(w.virtual.Create(t.Context(), w.service(name, change)))
		r := route(w.namespace, name, w.hostname(name))
		r.Spec.Rules[0].BackendRefs[0].Name = gatewayv1.ObjectName(name)
		w.must(w.virtual.Create(t.Context(), r))
		w.eventually(name+" is refused", func() bool {
			return w.says(name, gatewayv1.RouteConditionResolvedRefs, metav1.ConditionFalse, "BackendNotFound")
		})
		if w.hostService(name) != nil {
			t.Errorf("%s has a host Service", name)
		}
	}
}

type roundTripper func(*http.Request) (*http.Response, error)

func (f roundTripper) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// TestRoutesThatCannotBeWatched has a kind that answers a small question and neither a whole list nor a watch, as after a
// change of its definition.
func TestRoutesThatCannotBeWatched(t *testing.T) {
	w := routedWorld(t)
	w.serve()
	w.routeKind()
	w.stop()
	var broken atomic.Bool
	broken.Store(true)
	w.syncTimeout = 5 * time.Second
	w.transport = func(next http.RoundTripper) http.RoundTripper {
		return roundTripper(func(r *http.Request) (*http.Response, error) {
			if broken.Load() && strings.HasSuffix(r.URL.Path, "/httproutes") && r.URL.Query().Get("limit") != "1" {
				return nil, errors.New("the conversion of the kind does not answer")
			}
			return next.RoundTrip(r)
		})
	}
	w.start()
	record := func() string {
		w.must(w.sweeper.Pods.Guard.report(t.Context()))
		state := &corev1.ConfigMap{}
		w.must(w.host.Get(t.Context(), client.ObjectKey{Namespace: names.SystemNamespace(w.Name), Name: names.StateConfigMap}, state))
		return state.Data[names.StateRoutes]
	}
	time.Sleep(3 * w.syncTimeout) // A controller without its cache would have ended the syncer by now.
	w.must(w.virtual.Create(t.Context(), w.service("web", nil)))
	w.confirmed("web")
	w.pod("web", nil)
	w.eventually("Pods are synchronized", func() bool { return w.hostPod("web") != nil })
	if got := record(); got != names.RoutesUnreadable {
		t.Errorf("the record says %q", got)
	}
	w.must(w.virtual.Create(t.Context(), route(w.namespace, "web", w.hostname("web"))))

	broken.Store(false)
	// client-go waits up to 30 seconds between two attempts, and a random part of the same size on top.
	w.within(90*time.Second, "the route is on the host", func() bool { return w.hostRoute("web") != nil })
	if got := record(); got != "" {
		t.Errorf("the record still says %q", got)
	}
	broken.Store(true)
	if got := record(); got != names.RoutesUnreadable {
		t.Errorf("the record does not say that the kind broke later: %q", got)
	}
}

// TestTheDefinitionOfRoutesStays tries every way to take the kind away from the syncer.
func TestTheDefinitionOfRoutesStays(t *testing.T) {
	w := routedWorld(t)
	w.routeKind()
	crd := &unstructured.Unstructured{}
	crd.SetAPIVersion("apiextensions.k8s.io/v1")
	crd.SetKind("CustomResourceDefinition")
	w.must(virtualAPI.Get(t.Context(), client.ObjectKey{Name: routeCRD}, crd))
	redirect := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "apiregistration.k8s.io/v1", "kind": "APIService", "metadata": map[string]any{"name": "v9." + routeKind.Group},
		"spec": map[string]any{
			"group": routeKind.Group, "version": "v9", "groupPriorityMinimum": int64(100), "versionPriority": int64(10), "insecureSkipTLSVerify": true,
			"service": map[string]any{"namespace": "default", "name": "x"},
		},
	}}
	if err := virtualAPI.Create(t.Context(), redirect, client.DryRunAll); err == nil || !strings.Contains(err.Error(), "built-in API groups") {
		t.Errorf("another server for the group of routes: %v", err)
	}
	stopped := crd.DeepCopy()
	versions, _, _ := unstructured.NestedSlice(stopped.Object, "spec", "versions")
	for _, v := range versions {
		if version := v.(map[string]any); version["name"] == "v1" {
			version["served"] = false
		}
	}
	w.must(unstructured.SetNestedSlice(stopped.Object, versions, "spec", "versions"))
	labelled := crd.DeepCopy()
	labelled.SetLabels(map[string]string{"example.com/a": "b"})
	for name, c := range map[string]struct {
		err    error
		denied bool
	}{
		"delete":            {virtualAPI.Delete(t.Context(), crd, client.DryRunAll), true},
		"delete collection": {virtualAPI.DeleteAllOf(t.Context(), crd, client.DryRunAll), true},
		"stop v1":           {virtualAPI.Update(t.Context(), stopped, client.DryRunAll), true},
		"another change":    {virtualAPI.Update(t.Context(), labelled, client.DryRunAll), false},
	} {
		if denied := c.err != nil && strings.Contains(c.err.Error(), "need HTTPRoute v1"); denied != c.denied || !c.denied && c.err != nil {
			t.Errorf("%s: %v", name, c.err)
		}
	}
}

func (w *world) routeSpecForHost() gatewayv1.HTTPRouteSpec {
	return gatewayv1.HTTPRouteSpec{
		CommonRouteSpec: gatewayv1.CommonRouteSpec{ParentRefs: []gatewayv1.ParentReference{{
			Namespace: new(gatewayv1.Namespace("gateways")), Name: "public", SectionName: new(gatewayv1.SectionName("https")),
		}}},
		Hostnames: []gatewayv1.Hostname{gatewayv1.Hostname(w.hostname("web"))},
		Rules:     route("", "", "").Spec.Rules,
	}
}

func (w *world) routeForHost(spec gatewayv1.HTTPRouteSpec) *gatewayv1.HTTPRoute {
	return &gatewayv1.HTTPRoute{ObjectMeta: metav1.ObjectMeta{Namespace: w.workload(), Name: "r", Labels: w.labels()}, Spec: spec}
}

func onHostDirectly(config *rest.Config, w *world, spec gatewayv1.HTTPRouteSpec) error {
	return mustClient(config).Create(w.Context(), w.routeForHost(spec), client.DryRunAll)
}

// TestHostPolicyForRoutes goes past the translator, as a syncer that a developer has taken over could.
func TestHostPolicyForRoutes(t *testing.T) {
	w := routedWorld(t)
	const (
		name, parent, backend, filter = "a host name must be", "the only parent is", "a backend must be", "the filter is not allowed"
		pattern, size                 = "regular expressions", "at most 64 KiB"
	)
	hostname := func(text string) func(*gatewayv1.HTTPRouteSpec) {
		return func(s *gatewayv1.HTTPRouteSpec) { s.Hostnames = []gatewayv1.Hostname{gatewayv1.Hostname(text)} }
	}
	parents := func(change func(*gatewayv1.ParentReference)) func(*gatewayv1.HTTPRouteSpec) {
		return func(s *gatewayv1.HTTPRouteSpec) { change(&s.ParentRefs[0]) }
	}
	backends := func(change func(*gatewayv1.HTTPBackendRef)) func(*gatewayv1.HTTPRouteSpec) {
		return func(s *gatewayv1.HTTPRouteSpec) {
			// The second rule, so that a check of the first one only is not enough.
			s.Rules = append(s.Rules, *s.Rules[0].DeepCopy())
			change(&s.Rules[1].BackendRefs[0])
		}
	}
	filters := func(f gatewayv1.HTTPRouteFilter) func(*gatewayv1.HTTPRouteSpec) {
		return func(s *gatewayv1.HTTPRouteSpec) { s.Rules[0].Filters = []gatewayv1.HTTPRouteFilter{f} }
	}
	match := func(m gatewayv1.HTTPRouteMatch) func(*gatewayv1.HTTPRouteSpec) {
		// The second match, for the same reason.
		return func(s *gatewayv1.HTTPRouteSpec) { s.Rules[0].Matches = []gatewayv1.HTTPRouteMatch{{}, m} }
	}
	var headers []gatewayv1.HTTPHeader
	for i := range 16 {
		headers = append(headers, gatewayv1.HTTPHeader{Name: gatewayv1.HTTPHeaderName(fmt.Sprintf("x-%d", i)), Value: strings.Repeat("v", 4096)})
	}
	target := gatewayv1.BackendObjectReference{Name: "web", Port: new(gatewayv1.PortNumber(80))}
	// The largest route that the API takes must not cost too much.
	largest := func(s *gatewayv1.HTTPRouteSpec) {
		s.Hostnames, s.Rules = nil, nil
		for i := range 16 {
			s.Hostnames = append(s.Hostnames, gatewayv1.Hostname(w.hostname(fmt.Sprintf("%s%02d", strings.Repeat("a", 50), i))))
			rule := gatewayv1.HTTPRouteRule{}
			for range 16 {
				rule.BackendRefs = append(rule.BackendRefs, gatewayv1.HTTPBackendRef{BackendRef: gatewayv1.BackendRef{BackendObjectReference: target}})
			}
			s.Rules = append(s.Rules, rule)
		}
	}
	cases := map[string]struct {
		change func(*gatewayv1.HTTPRouteSpec)
		reason string
	}{
		"allowed":        {func(*gatewayv1.HTTPRouteSpec) {}, ""},
		"the largest":    {largest, ""},
		"the short name": {hostname(w.Name + "." + routeDomain), ""},
		"a redirect": {func(s *gatewayv1.HTTPRouteSpec) {
			s.Rules[0] = gatewayv1.HTTPRouteRule{Filters: []gatewayv1.HTTPRouteFilter{{Type: gatewayv1.HTTPRouteFilterRequestRedirect, RequestRedirect: &gatewayv1.HTTPRequestRedirectFilter{StatusCode: new(301)}}}}
		}, ""},
		"no host name":     {func(s *gatewayv1.HTTPRouteSpec) { s.Hostnames = nil }, name},
		"another cluster":  {hostname("web--other." + routeDomain), name},
		"a second name":    {func(s *gatewayv1.HTTPRouteSpec) { s.Hostnames = append(s.Hostnames, "other."+routeDomain) }, name},
		"the whole domain": {hostname("*." + routeDomain), name},
		"another domain":   {hostname(w.Name + ".example.com"), name},
		"no parent":        {func(s *gatewayv1.HTTPRouteSpec) { s.ParentRefs = nil }, parent},
		"two parents": {func(s *gatewayv1.HTTPRouteSpec) {
			s.ParentRefs = append(s.ParentRefs, gatewayv1.ParentReference{Name: "x"})
		}, parent},
		"another Gateway":  {parents(func(p *gatewayv1.ParentReference) { p.Name = "internal" }), parent},
		"own namespace":    {parents(func(p *gatewayv1.ParentReference) { p.Namespace = nil }), parent},
		"every listener":   {parents(func(p *gatewayv1.ParentReference) { p.SectionName = nil }), parent},
		"another listener": {parents(func(p *gatewayv1.ParentReference) { p.SectionName = new(gatewayv1.SectionName("api")) }), parent},
		"a parent port":    {parents(func(p *gatewayv1.ParentReference) { p.Port = new(gatewayv1.PortNumber(443)) }), parent},
		"a Service parent": {parents(func(p *gatewayv1.ParentReference) {
			p.Group, p.Kind = new(gatewayv1.Group("")), new(gatewayv1.Kind("Service"))
		}), parent},
		"a foreign backend": {backends(func(b *gatewayv1.HTTPBackendRef) { b.Namespace = new(gatewayv1.Namespace("vc-other")) }), backend},
		"another kind": {backends(func(b *gatewayv1.HTTPBackendRef) {
			b.Group, b.Kind = new(gatewayv1.Group("example.com")), new(gatewayv1.Kind("Service"))
		}), backend},
		"a kind of the core": {backends(func(b *gatewayv1.HTTPBackendRef) { b.Kind = new(gatewayv1.Kind("Pod")) }), backend},
		"a backend filter": {backends(func(b *gatewayv1.HTTPBackendRef) {
			b.Filters = []gatewayv1.HTTPRouteFilter{{Type: gatewayv1.HTTPRouteFilterRequestHeaderModifier, RequestHeaderModifier: &gatewayv1.HTTPHeaderFilter{Remove: []string{"a"}}}}
		}), backend},
		"a mirror": {filters(gatewayv1.HTTPRouteFilter{Type: gatewayv1.HTTPRouteFilterRequestMirror, RequestMirror: &gatewayv1.HTTPRequestMirrorFilter{BackendRef: target}}), filter},
		"an extension": {filters(gatewayv1.HTTPRouteFilter{Type: gatewayv1.HTTPRouteFilterExtensionRef,
			ExtensionRef: &gatewayv1.LocalObjectReference{Group: "traefik.io", Kind: "Middleware", Name: "x"}}), filter},
		"a Service with endpoints of the developer": {backends(func(b *gatewayv1.HTTPBackendRef) { b.Name = translate.UnselectedPrefix + "x" }), backend},
		"an exact match": {match(gatewayv1.HTTPRouteMatch{Path: &gatewayv1.HTTPPathMatch{Type: new(gatewayv1.PathMatchExact), Value: new("/a")},
			Headers: []gatewayv1.HTTPHeaderMatch{{Name: "x", Value: "y"}}, QueryParams: []gatewayv1.HTTPQueryParamMatch{{Name: "x", Value: "y"}}}), ""},
		"a pattern for the path": {match(gatewayv1.HTTPRouteMatch{Path: &gatewayv1.HTTPPathMatch{Type: new(gatewayv1.PathMatchRegularExpression), Value: new("/(a+)+$")}}), pattern},
		"a pattern for a header": {match(gatewayv1.HTTPRouteMatch{Headers: []gatewayv1.HTTPHeaderMatch{{Type: new(gatewayv1.HeaderMatchRegularExpression), Name: "x", Value: "(a+)+$"}}}), pattern},
		"a pattern in the query": {match(gatewayv1.HTTPRouteMatch{QueryParams: []gatewayv1.HTTPQueryParamMatch{{Type: new(gatewayv1.QueryParamMatchRegularExpression), Name: "x", Value: "(a+)+$"}}}), pattern},
		"timeouts": {func(s *gatewayv1.HTTPRouteSpec) {
			s.Rules[0].Timeouts = &gatewayv1.HTTPRouteTimeouts{Request: new(gatewayv1.Duration("10s"))}
		}, ""},
		"many backends with long names": {func(s *gatewayv1.HTTPRouteSpec) {
			largest(s)
			for i := range s.Rules {
				for j := range s.Rules[i].BackendRefs {
					s.Rules[i].BackendRefs[j].Name = gatewayv1.ObjectName(strings.Repeat("a", 253))
				}
			}
		}, size},
		"many large header fields": {filters(gatewayv1.HTTPRouteFilter{Type: gatewayv1.HTTPRouteFilterRequestHeaderModifier, RequestHeaderModifier: &gatewayv1.HTTPHeaderFilter{Set: headers}}), size},
	}
	w.eventually("the policy is active", func() bool {
		return onHostDirectly(hostConfig, w, gatewayv1.HTTPRouteSpec{}) != nil
	})
	for user, config := range map[string]*rest.Config{"administrator": hostConfig, "syncer": asHostSyncer(w)} {
		for what, c := range cases {
			spec := w.routeSpecForHost()
			c.change(&spec)
			err := onHostDirectly(config, w, spec)
			if c.reason == "" && err != nil || c.reason != "" && (err == nil || !strings.Contains(err.Error(), c.reason)) {
				t.Errorf("%s: %s: %v", user, what, err)
			}
		}
	}

	for what, c := range map[string]struct {
		change func(*unstructured.Unstructured)
		reason string
	}{
		"as it is":  {func(*unstructured.Unstructured) {}, ""},
		"no labels": {func(r *unstructured.Unstructured) { r.SetLabels(nil) }, "labels of its cluster"},
		"the labels of another cluster": {func(r *unstructured.Unstructured) {
			r.SetLabels(map[string]string{names.LabelCluster: "other", names.LabelClusterUID: "other"})
		}, "labels of its cluster"},
		"another label": {func(r *unstructured.Unstructured) {
			labels := r.GetLabels()
			labels["example.com/x"] = "y"
			r.SetLabels(labels)
		}, "no other labels and annotations"},
		"an annotation of the translator": {func(r *unstructured.Unstructured) { r.SetAnnotations(map[string]string{translate.AnnotationUID: "u"}) }, ""},
		"an annotation for another program": {func(r *unstructured.Unstructured) {
			r.SetAnnotations(map[string]string{"external-dns.alpha.kubernetes.io/target": "203.0.113.12"})
		}, "no other labels and annotations"},
	} {
		object, err := runtime.DefaultUnstructuredConverter.ToUnstructured(w.routeForHost(w.routeSpecForHost()))
		w.must(err)
		r := &unstructured.Unstructured{Object: object}
		r.SetGroupVersionKind(routeKind)
		c.change(r)
		if err := hostAPI.Create(t.Context(), r, client.DryRunAll); c.reason == "" && err != nil || c.reason != "" && (err == nil || !strings.Contains(err.Error(), c.reason)) {
			t.Errorf("%s: %v", what, err)
		}
	}

	grant := &unstructured.Unstructured{Object: map[string]any{"spec": map[string]any{
		"from": []any{map[string]any{"group": gatewayv1.GroupName, "kind": "HTTPRoute", "namespace": "vc-other"}}, "to": []any{map[string]any{"group": "", "kind": "Service"}},
	}}}
	grant.SetAPIVersion("gateway.networking.k8s.io/v1beta1")
	grant.SetKind("ReferenceGrant")
	grant.SetNamespace(w.workload())
	grant.SetName("g")
	if err := hostAPI.Create(t.Context(), grant, client.DryRunAll); err == nil || !strings.Contains(err.Error(), "the only kind") {
		t.Errorf("a ReferenceGrant: %v", err)
	}

	// A namespace selector does not leave out objects without a namespace.
	class := &gatewayv1.GatewayClass{ObjectMeta: metav1.ObjectMeta{Name: "proxy"}, Spec: gatewayv1.GatewayClassSpec{ControllerName: "example.com/gateway"}}
	if err := hostAPI.Create(t.Context(), class, client.DryRunAll); err != nil {
		t.Errorf("the administrator cannot create a GatewayClass: %v", err)
	}

	// The feature is switched off while a route exists.
	existing := &gatewayv1.HTTPRoute{ObjectMeta: metav1.ObjectMeta{Namespace: w.workload(), Name: "old", Labels: w.labels(), Finalizers: []string{"example.com/gateway"}}, Spec: w.routeSpecForHost()}
	w.must(hostAPI.Create(t.Context(), existing))
	bare := existing.DeepCopy()
	bare.Labels = nil
	if err := hostAPI.Update(t.Context(), bare); err == nil || !strings.Contains(err.Error(), "labels of its cluster") {
		t.Errorf("a route loses its labels: %v", err)
	}
	w.annotate(map[string]string{names.AnnotationRouteDomain: "", names.AnnotationRouteParent: "", names.AnnotationRoutePods: ""})
	w.eventually("a cluster without the feature gets no route", func() bool {
		err := onHostDirectly(hostConfig, w, w.routeSpecForHost())
		return err != nil && strings.Contains(err.Error(), "no addresses for applications")
	})
	changed := existing.DeepCopy()
	changed.Spec.Rules = append(changed.Spec.Rules, changed.Spec.Rules[0])
	if err := hostAPI.Update(t.Context(), changed); err == nil {
		t.Error("an old route was changed")
	}
	existing.Finalizers = nil
	w.must(hostAPI.Update(t.Context(), existing))
	w.must(hostAPI.Delete(t.Context(), existing))
}

// TestHostPolicyAndTranslatorAgreeOnNames sends all short names to both.
func TestHostPolicyAndTranslatorAgreeOnNames(t *testing.T) {
	w := routedWorld(t)
	ns := &corev1.Namespace{}
	w.must(hostAPI.Get(t.Context(), client.ObjectKey{Name: w.workload()}, ns))
	ns.Labels[names.LabelCluster] = "a"
	w.must(hostAPI.Update(t.Context(), ns))
	config := rest.CopyConfig(hostConfig)
	config.QPS = -1
	c := mustClient(config)
	send := func(hostname string) error {
		spec := w.routeSpecForHost()
		spec.Hostnames = []gatewayv1.Hostname{gatewayv1.Hostname(hostname)}
		return c.Create(t.Context(), &gatewayv1.HTTPRoute{ObjectMeta: metav1.ObjectMeta{Namespace: ns.Name, Name: "r", Labels: map[string]string{names.LabelCluster: "a", names.LabelClusterUID: w.UID}}, Spec: spec}, client.DryRunAll)
	}
	w.eventually("the policy is active and knows the new name", func() bool {
		return send("a."+routeDomain) == nil && send("other."+routeDomain) != nil
	})
	first := []string{strings.Repeat("b", 60) + "--a", strings.Repeat("b", 61) + "--a", "xn--b--a", "xn--a", "x--a"}
	last := []string{""}
	for range 6 {
		var next []string
		for _, l := range last {
			next = append(next, l+"a", l+"b", l+"-")
		}
		first, last = append(first, next...), next
	}
	owned := 0
	for _, label := range first {
		hostname := label + "." + routeDomain
		want, err := translate.OwnsHostname(hostname, "a", routeDomain), send(hostname)
		if want != (err == nil) {
			t.Errorf("%s: translator %t, host %v", hostname, want, err)
		}
		if want {
			owned++
		}
	}
	if owned < 20 {
		t.Errorf("only %d names were accepted", owned)
	}
}

// TestRouteQuota checks that the quota names the kind as the API server does.
func TestRouteQuota(t *testing.T) {
	w := routedWorld(t)
	quota := &corev1.ResourceQuota{}
	w.must(hostAPI.Get(t.Context(), client.ObjectKey{Namespace: w.workload(), Name: controlplane.BudgetName}, quota))
	quota.Status.Used["count/"+routeCRD] = quota.Status.Hard["count/"+routeCRD]
	w.must(hostAPI.Status().Update(t.Context(), quota))
	w.eventually("the host refuses one more route", func() bool {
		err := onHostDirectly(asHostSyncer(w), w, w.routeSpecForHost())
		return apierrors.IsForbidden(err) && strings.Contains(err.Error(), "exceeded quota")
	})
	w.serve()
	w.routeKind()
	w.must(w.virtual.Create(t.Context(), w.service("web", nil)))
	w.confirmed("web")
	w.must(w.virtual.Create(t.Context(), route(w.namespace, "web", w.hostname("web"))))
	w.eventually("the developer learns it", func() bool {
		return w.says("web", gatewayv1.RouteConditionAccepted, metav1.ConditionFalse, reasonRefusedByHost)
	})
}

func TestRoutesSurviveAnUnknownDatabase(t *testing.T) {
	w := routedWorld(t)
	w.serve()
	w.routeKind()
	w.must(w.virtual.Create(t.Context(), w.service("web", nil)))
	w.confirmed("web")
	w.must(w.virtual.Create(t.Context(), route(w.namespace, "web", w.hostname("web"))))
	w.eventually("the route is on the host", func() bool { return w.hostRoute("web") != nil })
	w.stop()
	w.must(w.virtual.Delete(t.Context(), &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: "kube-system", Name: storeName}}))
	w.must(w.virtual.Delete(t.Context(), w.virtualRoute("web")))
	w.start()
	state := &corev1.ConfigMap{}
	w.eventually("the syncer is paused", func() bool {
		w.must(w.host.Get(t.Context(), client.ObjectKey{Namespace: names.SystemNamespace(w.Name), Name: names.StateConfigMap}, state))
		return state.Data[keyPaused] != ""
	})
	w.must(w.virtual.Create(t.Context(), route(w.namespace, "new", w.hostname("new"))))
	time.Sleep(time.Second)
	if w.hostRoute("web") == nil {
		t.Error("the address is gone although the database is unknown")
	}
	if w.hostRoute("new") != nil {
		t.Error("a new address appeared although the database is unknown")
	}
}
