// Copyright The FastCluster Authors.
// SPDX-License-Identifier: Apache-2.0

package syncer

import (
	"context"
	"slices"

	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	"github.com/frans-hub-io/fastcluster/internal/translate"
)

// indexBackend finds host routes by the host Services that they name.
const indexBackend = "backend"

// GatewayReconciler lets the shared Gateway reach the Pods behind the Services of accepted routes, and no others. A request
// has the name of a host Service. Everything comes from the host, where the routes and Services have been checked.
type GatewayReconciler struct {
	Cluster Cluster
	Host    Side
	Guard   *Guard
	Events  events.EventRecorder
}

// Reconcile implements reconcile.Reconciler.
func (r *GatewayReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	if !r.Guard.Writable() {
		return ctrl.Result{RequeueAfter: pausedRetry}, nil
	}
	routes, err := r.routes(ctx, req.Name)
	if err != nil {
		return ctrl.Result{}, err
	}
	policy := &networkingv1.NetworkPolicy{}
	key := client.ObjectKey{Namespace: r.Cluster.workload(), Name: translate.GatewayPolicyName(req.Name)}
	if len(routes) == 0 {
		// Most Services have no route. A cache that is behind causes another event.
		if err := r.Host.Get(ctx, key, policy); apierrors.IsNotFound(err) {
			return ctrl.Result{}, nil
		}
	}
	found, err := live(ctx, r.Host.Live, key.Namespace, key.Name, policy)
	if err != nil {
		return ctrl.Result{}, err
	}
	service := &corev1.Service{}
	exists, err := live(ctx, r.Host.Live, r.Cluster.workload(), req.Name, service)
	if err != nil {
		return ctrl.Result{}, err
	}
	var desired *networkingv1.NetworkPolicy
	if exists && r.Cluster.owns(service) {
		desired = translate.GatewayPolicy(service, routes, r.Cluster.options())
	}
	switch {
	case desired == nil && !found:
		return ctrl.Result{}, nil
	case desired == nil:
		return ctrl.Result{}, r.Guard.removeDerived(ctx, policy)
	case found && policy.Annotations[translate.AnnotationUID] != desired.Annotations[translate.AnnotationUID]:
		return again(policy, r.Cluster, func() error { return r.Guard.removeDerived(ctx, policy) })
	case !found:
		err = r.Host.Create(ctx, desired)
	case !equality.Semantic.DeepEqual(policy.Spec, desired.Spec):
		updated := policy.DeepCopy()
		updated.Spec = desired.Spec
		err = r.Host.Patch(ctx, updated, client.MergeFrom(policy))
	}
	if err == nil || !refusedByHost(err) {
		return ctrl.Result{}, err
	}
	if found {
		// The old rules must not outlive the Service that they came from.
		if err := r.Guard.removeDerived(ctx, policy); err != nil {
			return ctrl.Result{}, err
		}
	}
	result := ctrl.Result{}
	for i := range routes {
		origin, virtual := routes[i].Annotations, newVirtualRoute()
		virtual.SetNamespace(origin[translate.AnnotationNamespace])
		virtual.SetName(origin[translate.AnnotationName])
		virtual.SetUID(types.UID(origin[translate.AnnotationUID]))
		result, _ = refusedObject(ctx, r.Events, virtual, err)
	}
	return result, nil
}

// routes returns the host routes that name a Service and that the Gateway has accepted.
func (r *GatewayReconciler) routes(ctx context.Context, service string) ([]gatewayv1.HTTPRoute, error) {
	if r.Cluster.AppGateway == nil {
		return nil, nil
	}
	list := &gatewayv1.HTTPRouteList{}
	if err := r.Host.List(ctx, list, client.InNamespace(r.Cluster.workload()), client.MatchingFields{indexBackend: service}); err != nil {
		return nil, err
	}
	return slices.DeleteFunc(list.Items, func(route gatewayv1.HTTPRoute) bool {
		return !route.DeletionTimestamp.IsZero() || !r.Cluster.accepted(&route)
	}), nil
}

// answer returns what the shared Gateway says about a host route.
func (c Cluster) answer(route *gatewayv1.HTTPRoute) []metav1.Condition {
	i := slices.IndexFunc(route.Status.Parents, func(p gatewayv1.RouteParentStatus) bool {
		return p.ParentRef.Namespace != nil && string(*p.ParentRef.Namespace) == c.AppGateway.Namespace && string(p.ParentRef.Name) == c.AppGateway.Name &&
			p.ParentRef.SectionName != nil && string(*p.ParentRef.SectionName) == c.AppGateway.Section
	})
	if i < 0 {
		return nil
	}
	return route.Status.Parents[i].Conditions
}

// accepted takes an answer for an earlier form of the route too. Otherwise every change would interrupt the application.
func (c Cluster) accepted(route *gatewayv1.HTTPRoute) bool {
	return meta.IsStatusConditionTrue(c.answer(route), string(gatewayv1.RouteConditionAccepted))
}

// closed returns the backends of an accepted route that the Gateway cannot connect to.
func (r *RouteReconciler) closed(ctx context.Context, route *gatewayv1.HTTPRoute) ([]string, error) {
	var out []string
	for _, name := range translate.Backends(route) {
		service, policy := &corev1.Service{}, &networkingv1.NetworkPolicy{}
		if found, err := live(ctx, r.Host.Live, r.Cluster.workload(), name, service); err != nil {
			return nil, err
		} else if !found {
			continue
		}
		needed := translate.GatewayPolicy(service, []gatewayv1.HTTPRoute{*route}, r.Cluster.options())
		if needed == nil {
			continue
		}
		if _, err := live(ctx, r.Host.Live, r.Cluster.workload(), needed.Name, policy); err != nil {
			return nil, err
		}
		if !opens(policy.Spec, needed.Spec) {
			out = append(out, service.Annotations[translate.AnnotationName])
		}
	}
	return out, nil
}

// opens reports whether a policy for the Gateway has everything that one route needs.
func opens(policy, needed networkingv1.NetworkPolicySpec) bool {
	return len(policy.Ingress) == 1 && equality.Semantic.DeepEqual(policy.PodSelector, needed.PodSelector) &&
		equality.Semantic.DeepEqual(policy.Ingress[0].From, needed.Ingress[0].From) &&
		!slices.ContainsFunc(needed.Ingress[0].Ports, func(p networkingv1.NetworkPolicyPort) bool {
			return !slices.ContainsFunc(policy.Ingress[0].Ports, func(open networkingv1.NetworkPolicyPort) bool { return equality.Semantic.DeepEqual(open, p) })
		})
}
