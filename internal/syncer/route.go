// Copyright The FastCluster Authors.
// SPDX-License-Identifier: Apache-2.0

package syncer

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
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
	reasonInUse = "ServiceInUseByRoute"

	// RouteController names the one status entry that belongs to the syncer.
	RouteController = names.Prefix + "gateway"

	// reasonRefusedByHost stands for every reason of the host that Gateway API does not define.
	reasonRefusedByHost = "RefusedByHost"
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

// Routes keeps copied EndpointSlices away from the shared Gateway, which may reach the Pods of every cluster. A copied
// address can go to another cluster while the syncer is down. So a host Service has either a copied slice or a route.
// Whoever adds one of them holds the lock from its check to its write.
type Routes struct {
	sync.Mutex
	Cluster Cluster
	Host    Side
}

// uses reports whether a host route names this host Service.
func (r *Routes) uses(ctx context.Context, service string) (bool, error) {
	if r.Cluster.AppGateway == nil {
		return false, nil
	}
	routes := &gatewayv1.HTTPRouteList{}
	if err := r.Host.Live.List(ctx, routes, client.InNamespace(r.Cluster.workload())); err != nil {
		return false, ignoreMissingKind(err)
	}
	return slices.ContainsFunc(routes.Items, func(route gatewayv1.HTTPRoute) bool { return slices.Contains(backendsOf(&route), service) }), nil
}

// copied reports whether a host Service has EndpointSlices of the syncer.
func (r *Routes) copied(ctx context.Context, service string) (bool, error) {
	list := &discoveryv1.EndpointSliceList{}
	err := r.Host.Live.List(ctx, list, client.InNamespace(r.Cluster.workload()),
		client.MatchingLabels{discoveryv1.LabelServiceName: service, discoveryv1.LabelManagedBy: translate.SliceManager})
	return len(list.Items) > 0, err
}

func ignoreMissingKind(err error) error {
	if meta.IsNoMatchError(err) || apierrors.IsNotFound(err) {
		return nil
	}
	return err
}

func backendsOf(host *gatewayv1.HTTPRoute) []string {
	var out []string
	for _, rule := range host.Spec.Rules {
		for _, ref := range rule.BackendRefs {
			out = append(out, string(ref.Name))
		}
	}
	return out
}

// RouteReconciler gives applications their addresses.
type RouteReconciler struct {
	Cluster       Cluster
	Host, Virtual Side
	Guard         *Guard
	Routes        *Routes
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

	missing, live, err := r.write(ctx, req.Namespace, desired, host, found, backends)
	if err != nil {
		result, err := refusedObject(ctx, r.Events, virtual, err)
		if err != nil {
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
		// A copied slice disappears without an event for the route.
		result.RequeueAfter = budgetRetry
		conditions = append(conditions[:1], routeCondition(gatewayv1.RouteConditionResolvedRefs, metav1.ConditionFalse, string(gatewayv1.RouteReasonBackendNotFound),
			shorten("a backend must be a Service of this namespace with an address and a selector; not usable: "+strings.Join(missing, ", "), 1000)))
	}
	return result, r.report(ctx, virtual, conditions)
}

// write brings the host route up to date and returns it with the backends that cannot be used. A backend that the host
// route does not name yet must be usable first. One that went away later stays, and the Gateway answers with an error for
// its share of the requests.
func (r *RouteReconciler) write(ctx context.Context, namespace string, desired, host *gatewayv1.HTTPRoute, found bool, backends []string) (missing []string, live *gatewayv1.HTTPRoute, err error) {
	r.Routes.Lock()
	defer r.Routes.Unlock()
	named, wait := backendsOf(host), false
	for _, name := range backends {
		ok, err := r.usable(ctx, namespace, name)
		if err != nil {
			return nil, nil, err
		}
		if !ok {
			missing = append(missing, name)
			wait = wait || !slices.Contains(named, translate.HostName(namespace, name))
		}
	}
	switch {
	case wait && found:
		return missing, host, nil
	case wait:
		return missing, nil, nil
	case !found:
		return missing, desired, r.Host.Create(ctx, desired)
	}
	updated := host.DeepCopy()
	updated.Spec = desired.Spec
	if equality.Semantic.DeepEqual(host.Spec, updated.Spec) {
		return missing, host, nil
	}
	return missing, updated, r.Host.Patch(ctx, updated, client.MergeFrom(host))
}

// usable reports whether the host itself computes the endpoints of a Service, on both sides and by live reads.
func (r *RouteReconciler) usable(ctx context.Context, namespace, name string) (bool, error) {
	virtual, host := &corev1.Service{}, &corev1.Service{}
	exists, found, err := pair(ctx, r.Cluster, r.Virtual, r.Host, ctrl.Request{NamespacedName: client.ObjectKey{Namespace: namespace, Name: name}}, virtual, host)
	if err != nil || !exists || !found {
		return false, err
	}
	if !translate.NeedsHostService(virtual) || len(virtual.Spec.Selector) == 0 || !virtual.DeletionTimestamp.IsZero() ||
		!r.Cluster.matches(host, virtual) || !host.DeletionTimestamp.IsZero() || translate.SelectsNoPod(host) {
		return false, nil
	}
	copied, err := r.Routes.copied(ctx, host.Name)
	return !copied, err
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
	i := slices.IndexFunc(host.Status.Parents, func(p gatewayv1.RouteParentStatus) bool {
		gateway := r.Cluster.AppGateway
		return p.ParentRef.Namespace != nil && string(*p.ParentRef.Namespace) == gateway.Namespace && string(p.ParentRef.Name) == gateway.Name &&
			p.ParentRef.SectionName != nil && string(*p.ParentRef.SectionName) == gateway.Section
	})
	if i < 0 {
		return pending
	}
	var out []metav1.Condition
	for _, kind := range []gatewayv1.RouteConditionType{gatewayv1.RouteConditionAccepted, gatewayv1.RouteConditionResolvedRefs} {
		c := meta.FindStatusCondition(host.Status.Parents[i].Conditions, string(kind))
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
