// Copyright The FastCluster Authors.
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	admissionv1 "k8s.io/api/admissionregistration/v1"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/dynamic"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	clienttesting "k8s.io/client-go/testing"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	"github.com/frans-hub-io/fastcluster/api/v1alpha1"
	"github.com/frans-hub-io/fastcluster/internal/controlplane"
	"github.com/frans-hub-io/fastcluster/internal/names"
)

func appGateway(t *testing.T) controlplane.Gateway {
	t.Helper()
	gateway, err := controlplane.ParseGateway("gateways/shared/https", "apps.example.com", "gateways/app=proxy")
	if err != nil {
		t.Fatal(err)
	}
	return gateway
}

func (h *harness) routed(name string) *v1alpha1.VirtualCluster {
	h.t.Helper()
	h.Settings.AppGateway = appGateway(h.t)
	vc := cluster(name)
	vc.Spec.Routing.Gateway = v1alpha1.RoutingShared
	return h.create(vc)
}

func routingReady(vc *v1alpha1.VirtualCluster) string {
	c := meta.FindStatusCondition(vc.Status.Conditions, v1alpha1.ConditionRoutingReady)
	if c == nil {
		return ""
	}
	return string(c.Status) + " " + c.Reason
}

// route creates a host route as the syncer does, with the answer of the Gateway.
func (h *harness) route(vc *v1alpha1.VirtualCluster, name string, accepted bool, hostnames ...gatewayv1.Hostname) {
	h.t.Helper()
	parent := gatewayv1.ParentReference{Namespace: new(gatewayv1.Namespace("gateways")), Name: "shared", SectionName: new(gatewayv1.SectionName("https"))}
	r := &gatewayv1.HTTPRoute{
		ObjectMeta: metav1.ObjectMeta{Namespace: names.WorkloadNamespace(vc.Name), Name: name, Labels: controlplane.Labels(vc, "")},
		Spec:       gatewayv1.HTTPRouteSpec{CommonRouteSpec: gatewayv1.CommonRouteSpec{ParentRefs: []gatewayv1.ParentReference{parent}}, Hostnames: hostnames},
	}
	if err := api.Create(h.t.Context(), r); err != nil {
		h.t.Fatal(err)
	}
	status := metav1.ConditionFalse
	if accepted {
		status = metav1.ConditionTrue
	}
	r.Status.Parents = []gatewayv1.RouteParentStatus{{ParentRef: parent, ControllerName: "example.com/gateway",
		Conditions: []metav1.Condition{{Type: "Accepted", Status: status, Reason: "X", LastTransitionTime: metav1.Now()}}}}
	if err := api.Status().Update(h.t.Context(), r); err != nil {
		h.t.Fatal(err)
	}
}

func (h *harness) settled(name string) {
	h.t.Helper()
	h.writes.Store(0)
	h.dynamic.ClearActions()
	h.mustReconcile(name)
	if n := h.writes.Load(); n != 0 {
		h.t.Errorf("%d host writes on a settled cluster", n)
	}
	for _, action := range h.dynamic.Actions() {
		if action.GetVerb() != "get" {
			h.t.Errorf("virtual write: %v", action)
		}
	}
}

func TestRouting(t *testing.T) {
	h := newHarness(t)
	h.routed("routes")
	workload := names.WorkloadNamespace("routes")
	vc := h.ready("routes")
	if got := routingReady(vc); got != "True Available" || vc.Status.Routing == nil || vc.Status.Routing.Count != 0 {
		t.Errorf("condition %q, status %+v", got, vc.Status.Routing)
	}
	ns := &corev1.Namespace{}
	h.get(ns, "", workload)
	if ns.Annotations[names.AnnotationRouteParent] != "gateways/shared/https" || ns.Annotations[names.AnnotationRouteDomain] != "apps.example.com" ||
		ns.Annotations[names.AnnotationRoutePods] != "gateways;app=proxy" {
		t.Errorf("annotations %v", ns.Annotations)
	}
	h.settled("routes")

	var many []gatewayv1.Hostname
	for i := range 11 {
		many = append(many, gatewayv1.Hostname(fmt.Sprintf("a%02d--routes.apps.example.com", i)))
	}
	h.route(vc, "one", true, many...)
	h.route(vc, "two", true, append(slices.Clone(many[:1]), "b00--routes.apps.example.com", "b01--routes.apps.example.com", "b02--routes.apps.example.com", "b03--routes.apps.example.com",
		"b04--routes.apps.example.com", "b05--routes.apps.example.com", "b06--routes.apps.example.com", "b07--routes.apps.example.com", "b08--routes.apps.example.com", "routes.apps.example.com")...)
	h.route(vc, "refused", false, "c--routes.apps.example.com")
	for i := range routesPerPage {
		h.route(vc, fmt.Sprintf("more-%d", i), i == 0, "a00--routes.apps.example.com")
	}
	vc = h.mustReconcile("routes")
	if s := vc.Status.Routing; s.Count != 21 || len(s.Hostnames) != 20 || s.Hostnames[0] != string(many[0]) || slices.Contains(s.Hostnames, "c--routes.apps.example.com") {
		t.Errorf("status %+v", s)
	}
	h.settled("routes")

	before := vc.DeepCopy()
	vc.Spec.Routing.Gateway = v1alpha1.RoutingNone
	if err := api.Patch(t.Context(), vc, client.MergeFrom(before)); err != nil {
		t.Fatal(err)
	}
	vc = h.mustReconcile("routes")
	if got := routingReady(vc); got != "" || vc.Status.Routing != nil {
		t.Errorf("condition %q, status %+v", got, vc.Status.Routing)
	}
	h.get(ns, "", workload)
	if ns.Annotations[names.AnnotationRouteParent] != "" || ns.Annotations[names.AnnotationRouteDomain] != "" || ns.Annotations[names.AnnotationRoutePods] != "" {
		t.Errorf("annotations %v", ns.Annotations)
	}
	if left := h.routes(workload); left != 0 {
		t.Errorf("%d routes are left", left)
	}
	h.controlPlaneUp("routes")
	h.mustReconcile("routes")
	h.settled("routes")
}

// TestTheOperatorClosesTheWayFromTheGateway has no syncer. The policies are there as syncers of different times left them.
func TestTheOperatorClosesTheWayFromTheGateway(t *testing.T) {
	h := newHarness(t)
	h.routed("ways")
	vc := h.ready("ways")
	workload := names.WorkloadNamespace("ways")
	peer := controlplane.GatewayPeer(vc, h.Settings)
	apiServer, _ := controlplane.SystemPods(vc.Name, string(vc.UID))
	pods := networkingv1.NetworkPolicyPeer{PodSelector: &metav1.LabelSelector{}}
	write := func(name string, peers ...networkingv1.NetworkPolicyPeer) {
		t.Helper()
		p := h.translated("ways", name)
		p.Spec.PolicyTypes = []networkingv1.PolicyType{networkingv1.PolicyTypeIngress}
		for _, peer := range peers {
			p.Spec.Ingress = append(p.Spec.Ingress, networkingv1.NetworkPolicyIngressRule{From: []networkingv1.NetworkPolicyPeer{peer}, Ports: []networkingv1.NetworkPolicyPort{{Port: new(intstr.FromInt32(8080))}}})
		}
		if err := api.Update(t.Context(), p); err != nil {
			t.Fatal(err)
		}
	}
	check := func(name string, want ...networkingv1.NetworkPolicyPeer) {
		t.Helper()
		p := &networkingv1.NetworkPolicy{}
		h.get(p, workload, name)
		var got []networkingv1.NetworkPolicyPeer
		for _, rule := range p.Spec.Ingress {
			if len(rule.From) != 1 || len(rule.Ports) != 1 {
				t.Errorf("%s: rule %+v", name, rule)
			}
			got = append(got, rule.From...)
		}
		if !equality.Semantic.DeepEqual(got, want) {
			t.Errorf("%s: sources %+v", name, got)
		}
	}
	noOpenPolicy := func() {
		t.Helper()
		if err := api.Get(t.Context(), client.ObjectKey{Namespace: workload, Name: names.GatewayPolicy}, &networkingv1.NetworkPolicy{}); !apierrors.IsNotFound(err) {
			t.Errorf("the policy for every Pod: %v", err)
		}
	}
	openAll := func() {
		t.Helper()
		if err := api.Create(t.Context(), &networkingv1.NetworkPolicy{
			ObjectMeta: metav1.ObjectMeta{Namespace: workload, Name: names.GatewayPolicy, Labels: controlplane.Labels(vc, "")},
			Spec:       networkingv1.NetworkPolicySpec{Ingress: []networkingv1.NetworkPolicyIngressRule{{From: []networkingv1.NetworkPolicyPeer{*peer}}}},
		}); err != nil {
			t.Fatal(err)
		}
	}

	noOpenPolicy()
	openAll()
	write("gateway.web", *peer)
	write("mixed", pods, *peer, apiServer.Peer)
	h.mustReconcile("ways")
	noOpenPolicy()
	check("gateway.web", *peer)
	check("mixed", pods, *peer, apiServer.Peer)
	h.settled("ways")

	// Other Pods serve the same Gateway now.
	gateway, err := controlplane.ParseGateway("gateways/shared/https", "apps.example.com", "gateways/app=proxy,version=2")
	if err != nil {
		t.Fatal(err)
	}
	h.Settings.AppGateway = gateway
	vc = h.mustReconcile("ways")
	check("gateway.web")
	check("mixed", pods, apiServer.Peer)
	peer = controlplane.GatewayPeer(vc, h.Settings)
	write("gateway.new", *peer)
	h.controlPlaneUp("ways")
	h.mustReconcile("ways")
	check("gateway.new", *peer)
	h.settled("ways")

	openAll()
	h = h.restarted()
	before := vc.DeepCopy()
	vc.Spec.Routing.Gateway = v1alpha1.RoutingNone
	if err := api.Patch(t.Context(), vc, client.MergeFrom(before)); err != nil {
		t.Fatal(err)
	}
	h.mustReconcile("ways")
	noOpenPolicy()
	check("gateway.new")
	check("mixed", pods, apiServer.Peer)
	h.controlPlaneUp("ways")
	h.mustReconcile("ways")
	h.settled("ways")
}

// withoutPolicies lets the test write a route that the host refuses today and that an earlier version could have left.
func withoutPolicies(t *testing.T, policy string) {
	t.Helper()
	binding := &admissionv1.ValidatingAdmissionPolicyBinding{}
	if err := api.Get(t.Context(), client.ObjectKey{Name: policy}, binding); err != nil {
		t.Fatal(err)
	}
	if err := api.Delete(t.Context(), binding); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		binding.ResourceVersion, binding.UID = "", ""
		if err := api.Create(context.Background(), binding); err != nil {
			t.Fatal(err)
		}
	})
}

// eventuallyCreate waits until the host does what its policies say.
func eventuallyCreate(t *testing.T, obj client.Object) {
	t.Helper()
	if err := wait.PollUntilContextTimeout(t.Context(), 100*time.Millisecond, 30*time.Second, true, func(ctx context.Context) (bool, error) {
		return api.Create(ctx, obj) == nil, nil
	}); err != nil {
		t.Fatal("the host does not take the object")
	}
}

// TestRoutesFollowTheSettings has no syncer. The operator alone takes routes away that do not fit any more.
func TestRoutesFollowTheSettings(t *testing.T) {
	h := newHarness(t)
	h.routed("moved")
	vc := h.ready("moved")
	workload := names.WorkloadNamespace("moved")
	left := func() (out []string) {
		t.Helper()
		list := &gatewayv1.HTTPRouteList{}
		if err := api.List(t.Context(), list, client.InNamespace(workload)); err != nil {
			t.Fatal(err)
		}
		for _, r := range list.Items {
			out = append(out, r.Name)
		}
		return out
	}
	h.route(vc, "web", true, "web--moved.apps.example.com")
	h.mustReconcile("moved")
	if got := left(); !slices.Equal(got, []string{"web"}) {
		t.Fatalf("routes %q", got)
	}

	move := func(listener, domain string) {
		t.Helper()
		gateway, err := controlplane.ParseGateway(listener, domain, "gateways/app=proxy")
		if err != nil {
			t.Fatal(err)
		}
		h.Settings.AppGateway = gateway
		vc = h.mustReconcile("moved")
		if got := left(); len(got) != 0 || vc.Status.Routing == nil || vc.Status.Routing.Count != 0 {
			t.Errorf("%s %s: routes %q, status %+v", listener, domain, got, vc.Status.Routing)
		}
	}
	move("gateways/shared/https", "new.example.net")
	h.controlPlaneUp("moved")
	h.mustReconcile("moved")
	h.settled("moved")
	h.route(vc, "web", true, "web--moved.new.example.net")
	h.mustReconcile("moved")
	if got := left(); len(got) != 1 {
		t.Fatalf("a route for the new domain: %q", got)
	}
	move("gateways/other/https", "new.example.net")

	withoutPolicies(t, "fastcluster-workload-routes")
	bare := &gatewayv1.HTTPRoute{ObjectMeta: metav1.ObjectMeta{Namespace: workload, Name: "bare"}, Spec: gatewayv1.HTTPRouteSpec{
		CommonRouteSpec: gatewayv1.CommonRouteSpec{ParentRefs: []gatewayv1.ParentReference{{Namespace: new(gatewayv1.Namespace("gateways")), Name: "other", SectionName: new(gatewayv1.SectionName("https"))}}},
		Hostnames:       []gatewayv1.Hostname{"web--moved.new.example.net"},
	}}
	eventuallyCreate(t, bare.DeepCopy())
	h.mustReconcile("moved")
	if got := left(); len(got) != 0 {
		t.Errorf("a route without the labels of the cluster: %q", got)
	}
	eventuallyCreate(t, bare.DeepCopy())
	before := vc.DeepCopy()
	vc.Spec.Routing.Gateway = v1alpha1.RoutingNone
	if err := api.Patch(t.Context(), vc, client.MergeFrom(before)); err != nil {
		t.Fatal(err)
	}
	h.mustReconcile("moved")
	if got := left(); len(got) != 0 {
		t.Errorf("a route without the labels of the cluster after None: %q", got)
	}
}

func (h *harness) routes(namespace string) int {
	h.t.Helper()
	list := &gatewayv1.HTTPRouteList{}
	if err := api.List(h.t.Context(), list, client.InNamespace(namespace)); err != nil {
		h.t.Fatal(err)
	}
	return len(list.Items)
}

func TestRoutingWithoutAGateway(t *testing.T) {
	h := newHarness(t)
	h.routed("no-gateway")
	h.Settings.AppGateway = controlplane.Gateway{}
	if got := routingReady(h.ready("no-gateway")); got != "False NoGateway" {
		t.Error(got)
	}

	h = newHarness(t)
	h.routed("no-gateway-api")
	h.APIReader = interceptor.NewClient(asOperator, interceptor.Funcs{
		List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
			if _, ok := list.(*gatewayv1.HTTPRouteList); ok {
				return &meta.NoKindMatchError{}
			}
			return c.List(ctx, list, opts...)
		},
	})
	if got := routingReady(h.ready("no-gateway-api")); got != "False NoGatewayAPI" {
		t.Error(got)
	}
	syncer := &appsv1.Deployment{}
	h.get(syncer, names.SystemNamespace("no-gateway-api"), names.ComponentSyncer)
	if command := syncer.Spec.Template.Spec.Containers[0].Command; slices.Contains(command, "--app-domain=apps.example.com") {
		t.Errorf("the syncer would wait for routes of the host: %q", command)
	}
}

// TestVirtualRouteDefinition checks that a developer who breaks the kind harms only the addresses of the cluster.
func TestVirtualRouteDefinition(t *testing.T) {
	h := newHarness(t)
	h.routed("route-kind")
	crd, err := controlplane.RouteCRD()
	if err != nil {
		t.Fatal(err)
	}
	own := crd.DeepCopy()
	if err := unstructured.SetNestedSlice(own.Object, []any{map[string]any{"name": "v1", "served": false}, map[string]any{"name": "v1beta1", "served": true}}, "spec", "versions"); err != nil {
		t.Fatal(err)
	}
	h.dynamic = dynamicfake.NewSimpleDynamicClient(runtime.NewScheme(), own)
	if got := routingReady(h.ready("route-kind")); got != "False KindNotServed" {
		t.Error(got)
	}
	h.settled("route-kind")

	h.dynamic = dynamicfake.NewSimpleDynamicClient(runtime.NewScheme(), crd.DeepCopy())
	state := &corev1.ConfigMap{}
	h.get(state, names.SystemNamespace("route-kind"), names.StateConfigMap)
	for value, want := range map[string]string{names.RoutesUnreadable: "False KindNotReadable", "anything else": "True Available"} {
		state.Data = map[string]string{names.StateRoutes: value}
		if err := api.Update(t.Context(), state); err != nil {
			t.Fatal(err)
		}
		vc := h.mustReconcile("route-kind")
		if got := routingReady(vc); got != want || vc.Status.Phase != v1alpha1.PhaseReady {
			t.Errorf("%s: %s, phase %s", value, got, vc.Status.Phase)
		}
	}
	h.dynamic.PrependReactor("get", "*", func(clienttesting.Action) (bool, runtime.Object, error) { return true, nil, errors.New("no answer") })
	if got := routingReady(h.mustReconcile("route-kind")); got != "False KindNotInstalled" {
		t.Error(got)
	}
}

func TestRetainedNamespaceHasNoRoutes(t *testing.T) {
	h := newHarness(t)
	h.routed("retained-routes")
	vc := h.ready("retained-routes")
	workload := names.WorkloadNamespace(vc.Name)
	h.route(vc, "one", true, "retained-routes.apps.example.com")
	volume := &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{Namespace: workload, Name: "data"}, Spec: corev1.PersistentVolumeClaimSpec{
		AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
		Resources:   corev1.VolumeResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceStorage: resource.MustParse("1Gi")}},
	}}
	// The quota controller does not run here, so the quota refuses every new object that it counts.
	if err := api.DeleteAllOf(t.Context(), &corev1.ResourceQuota{}, client.InNamespace(workload)); err != nil {
		t.Fatal(err)
	}
	if err := api.Create(t.Context(), volume); err != nil {
		t.Fatal(err)
	}
	if err := api.Delete(t.Context(), vc); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := h.reconcile(vc.Name); err != nil {
			t.Fatal(err)
		}
		h.later()
	}
	ns := &corev1.Namespace{}
	h.get(ns, "", workload)
	if left := h.routes(workload); left != 0 || ns.Labels[names.LabelRetained] != "true" {
		t.Errorf("%d routes are left, labels %v", left, ns.Labels)
	}
}

func TestOperatorRightsForRoutes(t *testing.T) {
	h := newHarness(t)
	h.routed("route-rights")
	h.ready("route-rights")
	workload := names.WorkloadNamespace("route-rights")
	for what, err := range map[string]error{
		"delete another NetworkPolicy": asOperator.Delete(t.Context(), &networkingv1.NetworkPolicy{ObjectMeta: metav1.ObjectMeta{Namespace: workload, Name: "default-deny"}}),
		"create a route": asOperator.Create(t.Context(), &gatewayv1.HTTPRoute{ObjectMeta: metav1.ObjectMeta{Namespace: workload, Name: "x"},
			Spec: gatewayv1.HTTPRouteSpec{Hostnames: []gatewayv1.Hostname{"route-rights.apps.example.com"}}}),
		"list routes of the host": asOperator.List(t.Context(), &gatewayv1.HTTPRouteList{}),
	} {
		if !apierrors.IsForbidden(err) {
			t.Errorf("%s: %v", what, err)
		}
	}
}

func (h *harness) connectDynamic(*v1alpha1.VirtualCluster, map[string][]byte) (dynamic.Interface, error) {
	return h.dynamic, nil
}
