// Copyright The FastCluster Authors.
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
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
	policy := &networkingv1.NetworkPolicy{}
	h.get(policy, workload, names.GatewayPolicy)
	if peers := policy.Spec.Ingress[0].From; len(peers) != 1 || peers[0].NamespaceSelector.MatchLabels[corev1.LabelMetadataName] != "gateways" ||
		peers[0].PodSelector.MatchLabels["app"] != "proxy" || len(policy.Spec.PodSelector.MatchLabels) != 0 || !slices.Equal(policy.Spec.PolicyTypes, []networkingv1.PolicyType{networkingv1.PolicyTypeIngress}) {
		t.Errorf("policy %+v", policy.Spec)
	}
	ns := &corev1.Namespace{}
	h.get(ns, "", workload)
	if ns.Annotations[names.AnnotationRouteParent] != "gateways/shared/https" || ns.Annotations[names.AnnotationRouteDomain] != "apps.example.com" {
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
	if err := api.Get(t.Context(), client.ObjectKeyFromObject(policy), policy); !apierrors.IsNotFound(err) {
		t.Errorf("the Gateway still reaches the Pods: %v", err)
	}
	h.get(ns, "", workload)
	if ns.Annotations[names.AnnotationRouteParent] != "" || ns.Annotations[names.AnnotationRouteDomain] != "" {
		t.Errorf("annotations %v", ns.Annotations)
	}
	if left := h.routes(workload); left != 0 {
		t.Errorf("%d routes are left", left)
	}
	h.controlPlaneUp("routes")
	h.mustReconcile("routes")
	h.settled("routes")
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
	if err := h.reconcile(vc.Name); err != nil {
		t.Fatal(err)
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
