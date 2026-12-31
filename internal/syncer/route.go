// Copyright The FastCluster Authors.
// SPDX-License-Identifier: Apache-2.0

package syncer

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	"github.com/frans-hub-io/fastcluster/internal/names"
	"github.com/frans-hub-io/fastcluster/internal/translate"
)

const (
	reasonRoute = "HTTPRouteRejected"

	// RouteController names the one status entry that belongs to the syncer.
	RouteController = names.Prefix + "gateway"

	// reasonRefusedByHost stands for every reason of the host that Gateway API does not define.
	reasonRefusedByHost = "RefusedByHost"
	// reasonNotOpen means that the NetworkPolicy for a backend is not on the host.
	reasonNotOpen = "BackendNotOpen"
)

var routeKind = gatewayv1.SchemeGroupVersion.WithKind("HTTPRoute")

// routeTexts are the reasons that are copied from the host, each with the only text that the developer sees.
var routeTexts = map[gatewayv1.RouteConditionReason]string{
	gatewayv1.RouteReasonAccepted:                   "the host Gateway has accepted the route",
	gatewayv1.RouteReasonNotAllowedByListeners:      "the host Gateway does not accept routes of this cluster",
	gatewayv1.RouteReasonNoMatchingListenerHostname: "the host Gateway does not serve these host names",
	gatewayv1.RouteReasonNoMatchingParent:           "the host has no such Gateway",
	gatewayv1.RouteReasonUnsupportedValue:           "the host Gateway does not support a value of the route",
	gatewayv1.RouteReasonPending:                    "the host Gateway has not looked at the route yet",
	gatewayv1.RouteReasonIncompatibleFilters:        "the host Gateway cannot combine the filters of the route",
	gatewayv1.RouteReasonResolvedRefs:               "every backend is known to the host Gateway",
	gatewayv1.RouteReasonRefNotPermitted:            "the host Gateway may not use a backend",
	gatewayv1.RouteReasonInvalidKind:                "the host Gateway does not support the kind of a backend",
	gatewayv1.RouteReasonBackendNotFound:            "the host Gateway does not find a backend",
	gatewayv1.RouteReasonUnsupportedProtocol:        "the host Gateway does not support the protocol of a backend",
}

// RouteReconciler gives applications their addresses.
type RouteReconciler struct {
	Cluster       Cluster
	Host, Virtual Side
	Guard         *Guard
	Events        events.EventRecorder
	Now           func() time.Time

	notices notices
}

func newVirtualRoute() *unstructured.Unstructured {
	route := &unstructured.Unstructured{}
	route.SetGroupVersionKind(routeKind)
	return route
}

// Reconcile implements reconcile.Reconciler.
func (r *RouteReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	if !r.Guard.Writable() {
		return ctrl.Result{RequeueAfter: pausedRetry}, nil
	}
	virtual, host := newVirtualRoute(), &gatewayv1.HTTPRoute{}
	exists, found, err := pair(ctx, r.Cluster, r.Virtual, r.Host, req, virtual, host)
	if err != nil {
		return ctrl.Result{}, err
	}
	exists = exists && virtual.GetDeletionTimestamp().IsZero() && validIdentity(virtual)
	var desired *gatewayv1.HTTPRoute
	var backends []string
	var note string
	if exists {
		var problems []string
		route, services, refused := translate.HTTPRoute(virtual, r.Cluster.options())
		for _, p := range refused {
			problems = append(problems, p.Error())
		}
		desired, backends, note = route, services, strings.Join(problems, "; ")
	}
	if desired == nil {
		if found && r.Cluster.owns(host) {
			if err := r.Guard.removeDerived(ctx, host); err != nil {
				return ctrl.Result{}, err
			}
		}
		if note == "" {
			r.notices.forget(req.NamespacedName)
			if !exists {
				return ctrl.Result{}, nil
			}
			return ctrl.Result{}, r.report(ctx, virtual, nil)
		}
		markUnsynced(ctx)
		note = shorten("not available here: "+note, 1000)
		if r.notices.first(virtual, note, r.Now()) {
			r.Events.Eventf(virtual, nil, corev1.EventTypeWarning, reasonRoute, "Sync", "%s", note)
		}
		return ctrl.Result{RequeueAfter: noticePeriod}, r.report(ctx, virtual, []metav1.Condition{
			routeCondition(gatewayv1.RouteConditionAccepted, metav1.ConditionFalse, string(gatewayv1.RouteReasonUnsupportedValue), note),
		})
	}
	r.notices.forget(req.NamespacedName)
	if found && !r.Cluster.matches(host, virtual) {
		return again(host, r.Cluster, func() error { return r.Guard.removeDerived(ctx, host) })
	}

	missing, err := r.missing(ctx, req.Namespace, backends)
	if err != nil {
		return ctrl.Result{}, err
	}
	live, err := r.write(ctx, desired, host, found)
	if err != nil {
		waits := isDelayed(err)
		result, err := refusedObject(ctx, r.Events, virtual, err)
		if err != nil || waits {
			return result, err
		}
		return result, r.report(ctx, virtual, []metav1.Condition{
			routeCondition(gatewayv1.RouteConditionAccepted, metav1.ConditionFalse, reasonRefusedByHost, "the host does not take the route; an Event has the reason"),
		})
	}
	conditions := r.fromHost(ctx, live)
	result := ctrl.Result{}
	if len(missing) > 0 {
		markUnsynced(ctx)
		result.RequeueAfter = budgetRetry
		conditions = append(conditions[:1], routeCondition(gatewayv1.RouteConditionResolvedRefs, metav1.ConditionFalse, string(gatewayv1.RouteReasonBackendNotFound),
			shorten("a backend must be a Service of this namespace that has an address and was created with a selector; not usable: "+strings.Join(missing, ", "), 1000)))
	} else if conditions[0].Status == metav1.ConditionTrue {
		closed, err := r.closed(ctx, live)
		if err != nil {
			return ctrl.Result{}, err
		}
		if len(closed) > 0 {
			markUnsynced(ctx)
			conditions = append(conditions[:1], routeCondition(gatewayv1.RouteConditionResolvedRefs, metav1.ConditionFalse, reasonNotOpen,
				shorten("the host Gateway cannot connect to these backends yet; if this stays, an Event has the reason: "+strings.Join(closed, ", "), 1000)))
		}
	}
	return result, r.report(ctx, virtual, conditions)
}

// write brings the host route up to date and returns it. The Gateway answers with an error for a backend that is missing.
func (r *RouteReconciler) write(ctx context.Context, desired, host *gatewayv1.HTTPRoute, found bool) (*gatewayv1.HTTPRoute, error) {
	if !found {
		return desired, r.Host.Create(ctx, desired)
	}
	updated := host.DeepCopy()
	updated.Spec = desired.Spec
	if equality.Semantic.DeepEqual(host.Spec, updated.Spec) {
		return host, nil
	}
	return updated, r.Host.Patch(ctx, updated, client.MergeFrom(host))
}

// missing returns the backends without a host Service that a route may name. A Service that was created without a selector
// has another name there.
func (r *RouteReconciler) missing(ctx context.Context, namespace string, backends []string) (out []string, err error) {
	for _, name := range backends {
		virtual, host := &corev1.Service{}, &corev1.Service{}
		exists, err := live(ctx, r.Virtual.Live, namespace, name, virtual)
		if err != nil {
			return nil, err
		}
		found, err := live(ctx, r.Host.Live, r.Cluster.workload(), translate.ServiceName(namespace, name, true), host)
		if err != nil {
			return nil, err
		}
		if !exists || !found || !r.Cluster.matches(host, virtual) || !virtual.DeletionTimestamp.IsZero() || !host.DeletionTimestamp.IsZero() ||
			!translate.NeedsHostService(virtual) || len(virtual.Spec.Selector) == 0 {
			out = append(out, name)
		}
	}
	return out, nil
}

func routeCondition(kind gatewayv1.RouteConditionType, status metav1.ConditionStatus, reason, message string) metav1.Condition {
	return metav1.Condition{Type: string(kind), Status: status, Reason: reason, Message: message}
}

// fromHost returns what the host Gateway says about a route, without its own words. Accepted is always the first one.
func (r *RouteReconciler) fromHost(ctx context.Context, host *gatewayv1.HTTPRoute) []metav1.Condition {
	pending := []metav1.Condition{routeCondition(gatewayv1.RouteConditionAccepted, metav1.ConditionUnknown,
		string(gatewayv1.RouteReasonPending), routeTexts[gatewayv1.RouteReasonPending])}
	if host == nil {
		return pending
	}
	answer := r.Cluster.answer(host)
	var out []metav1.Condition
	for _, kind := range []gatewayv1.RouteConditionType{gatewayv1.RouteConditionAccepted, gatewayv1.RouteConditionResolvedRefs} {
		c := meta.FindStatusCondition(answer, string(kind))
		if c == nil || c.ObservedGeneration > 0 && c.ObservedGeneration < host.Generation {
			if kind == gatewayv1.RouteConditionAccepted {
				return pending
			}
			continue
		}
		reason, text := c.Reason, routeTexts[gatewayv1.RouteConditionReason(c.Reason)]
		switch {
		case c.Status == metav1.ConditionTrue:
			reason = string(kind) // Both conditions have one reason of the same name when they are true.
			text = routeTexts[gatewayv1.RouteConditionReason(reason)]
		case text == "":
			log.FromContext(ctx).Info("The host Gateway refuses a route", "hostRoute", host.Name, "reason", c.Reason, "message", shorten(c.Message, 1000))
			reason, text = reasonRefusedByHost, "refused by the host Gateway"
		}
		out = append(out, routeCondition(kind, c.Status, reason, text))
	}
	return out
}

// report writes the entry of the syncer in the status of a virtual route and leaves every other one alone. Without
// conditions it removes the entry.
func (r *RouteReconciler) report(ctx context.Context, virtual *unstructured.Unstructured, conditions []metav1.Condition) error {
	parents, _, _ := unstructured.NestedSlice(virtual.Object, "status", "parents")
	entry := gatewayv1.RouteParentStatus{ParentRef: translate.SharedGateway, ControllerName: RouteController}
	next, at := []any{}, -1
	for _, parent := range parents {
		if p, ok := parent.(map[string]any); !ok || p["controllerName"] != RouteController {
			next = append(next, parent)
			continue
		} else if at < 0 && len(conditions) > 0 {
			known := gatewayv1.RouteParentStatus{}
			if runtime.DefaultUnstructuredConverter.FromUnstructured(p, &known) == nil {
				entry.Conditions = known.Conditions
			}
			at, next = len(next), append(next, nil)
		}
	}
	if len(conditions) > 0 {
		entry.Conditions = slices.DeleteFunc(entry.Conditions, func(c metav1.Condition) bool {
			return meta.FindStatusCondition(conditions, c.Type) == nil
		})
		for _, c := range conditions {
			c.ObservedGeneration = virtual.GetGeneration()
			meta.SetStatusCondition(&entry.Conditions, c)
		}
		object, err := runtime.DefaultUnstructuredConverter.ToUnstructured(&entry)
		if err != nil {
			return err
		}
		if at < 0 {
			at, next = len(next), append(next, nil)
		}
		next[at] = object
	}
	if len(parents) == len(next) && equality.Semantic.DeepEqual(parents, next) {
		return nil
	}
	updated := virtual.DeepCopy()
	if err := unstructured.SetNestedSlice(updated.Object, next, "status", "parents"); err != nil {
		return fmt.Errorf("status of a route: %w", err)
	}
	return client.IgnoreNotFound(r.Virtual.Status().Patch(ctx, updated, client.MergeFromWithOptions(virtual, client.MergeFromWithOptimisticLock{})))
}
