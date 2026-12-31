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
	discoveryv1 "k8s.io/api/discovery/v1"
	networkingv1 "k8s.io/api/networking/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	"github.com/frans-hub-io/fastcluster/internal/names"
	"github.com/frans-hub-io/fastcluster/internal/translate"
)

const (
	reasonPolicy   = "NetworkPolicyRejected"
	reasonEndpoint = "EndpointRejected"

	indexPodIP   = "podIP"
	indexAddress = "address"
)

// EndpointSliceReconciler serves Services without a selector. A host EndpointSlice may only name Pods of this cluster.
type EndpointSliceReconciler struct {
	Cluster       Cluster
	Host, Virtual Side
	Guard         *Guard
	Events        events.EventRecorder
	Now           func() time.Time

	notices notices
}

// Reconcile implements reconcile.Reconciler.
func (r *EndpointSliceReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	if !r.Guard.Writable() {
		return ctrl.Result{RequeueAfter: pausedRetry}, nil
	}
	if idle, err := r.idle(ctx, req); err != nil {
		return ctrl.Result{}, err
	} else if idle {
		r.notices.forget(req.NamespacedName)
		return ctrl.Result{}, nil
	}
	virtual, host := &discoveryv1.EndpointSlice{}, &discoveryv1.EndpointSlice{}
	exists, found, err := pair(ctx, r.Cluster, r.Virtual, r.Host, req, virtual, host)
	if err != nil {
		return ctrl.Result{}, err
	}
	service, wanted := virtual.Labels[discoveryv1.LabelServiceName], false
	if exists && virtual.DeletionTimestamp.IsZero() && validIdentity(virtual) && service != "" {
		if wanted, err = r.withoutSelector(ctx, req.Namespace, service); err != nil {
			return ctrl.Result{}, err
		}
	}
	if !wanted {
		r.notices.forget(req.NamespacedName)
		if !found || !r.Cluster.owns(host) {
			return ctrl.Result{}, nil
		}
		return ctrl.Result{}, r.Guard.removeDerived(ctx, host)
	}
	if found && (!r.Cluster.matches(host, virtual) || host.AddressType != virtual.AddressType) {
		return again(host, r.Cluster, func() error { return r.Guard.removeDerived(ctx, host) })
	}

	var lookup error
	desired, refused := translate.EndpointSlice(virtual, service, func(address string) *corev1.Pod {
		pod, err := r.podOf(ctx, address)
		if err != nil {
			lookup = err
		}
		return pod
	}, r.Cluster.options())
	if lookup != nil {
		return ctrl.Result{}, lookup
	}
	if len(refused) > 0 {
		markUnsynced(ctx)
		note := "only addresses of running Pods of this cluster are allowed; left out: " + strings.Join(refused, ", ")
		if r.notices.first(virtual, note, r.Now()) {
			r.Events.Eventf(virtual, nil, corev1.EventTypeWarning, reasonEndpoint, "Sync", "%s", shorten(note, 1000))
		}
	}
	if !found {
		return r.refused(ctx, virtual, r.Host.Create(ctx, desired))
	}
	updated := host.DeepCopy()
	updated.Labels, updated.Ports, updated.Endpoints = desired.Labels, desired.Ports, desired.Endpoints
	if equality.Semantic.DeepEqual(host, updated) {
		return ctrl.Result{}, nil
	}
	return r.refused(ctx, virtual, r.Host.Patch(ctx, updated, client.MergeFrom(host)))
}

func (r *EndpointSliceReconciler) refused(ctx context.Context, virtual *discoveryv1.EndpointSlice, err error) (ctrl.Result, error) {
	return refusedObject(ctx, r.Events, virtual, err)
}

// idle answers from the caches. The controllers of the virtual cluster write a slice for each Service with a selector, and
// those are never copied. A cache that is behind causes another event.
func (r *EndpointSliceReconciler) idle(ctx context.Context, req ctrl.Request) (bool, error) {
	host := client.ObjectKey{Namespace: r.Cluster.workload(), Name: translate.HostName(req.Namespace, req.Name)}
	if err := r.Host.Get(ctx, host, &discoveryv1.EndpointSlice{}); !apierrors.IsNotFound(err) {
		return false, err
	}
	virtual, service := &discoveryv1.EndpointSlice{}, &corev1.Service{}
	if err := r.Virtual.Get(ctx, req.NamespacedName, virtual); err != nil {
		return apierrors.IsNotFound(err), client.IgnoreNotFound(err)
	}
	key := client.ObjectKey{Namespace: req.Namespace, Name: virtual.Labels[discoveryv1.LabelServiceName]}
	if key.Name == "" {
		return true, nil
	}
	if err := r.Virtual.Get(ctx, key, service); err != nil {
		return apierrors.IsNotFound(err), client.IgnoreNotFound(err)
	}
	return len(service.Spec.Selector) > 0, nil
}

// withoutSelector asks both sides. While the host Service still selects Pods, the host keeps its own slices for it, and a
// copy would add to them. The host takes copies only for a Service that was created without a selector.
func (r *EndpointSliceReconciler) withoutSelector(ctx context.Context, namespace, name string) (bool, error) {
	service, host := &corev1.Service{}, &corev1.Service{}
	if err := r.Virtual.Get(ctx, client.ObjectKey{Namespace: namespace, Name: name}, service); err != nil {
		return false, client.IgnoreNotFound(err)
	}
	if !translate.NeedsHostService(service) || len(service.Spec.Selector) > 0 || !service.DeletionTimestamp.IsZero() {
		return false, nil
	}
	found, err := live(ctx, r.Host.Live, r.Cluster.workload(), translate.ServiceName(namespace, name, false), host)
	return found && r.Cluster.matches(host, service) && translate.TakesSlices(host), err
}

// podOf finds the running Pod of this cluster that has an address now. Another cluster can get the address next.
func (r *EndpointSliceReconciler) podOf(ctx context.Context, address string) (*corev1.Pod, error) {
	pods := &corev1.PodList{}
	if err := r.Host.List(ctx, pods, client.InNamespace(r.Cluster.workload()), client.MatchingFields{indexPodIP: address}); err != nil {
		return nil, err
	}
	for i := range pods.Items {
		if p := &pods.Items[i]; r.Cluster.owns(p) && !terminal(p) {
			return p, nil
		}
	}
	return nil, nil
}

// NetworkPolicyReconciler copies NetworkPolicies. The labels of the Pods that they close are written by PodReconciler.
type NetworkPolicyReconciler struct {
	Cluster       Cluster
	Host, Virtual Side
	Guard         *Guard
	Events        events.EventRecorder
	Now           func() time.Time

	notices, refused notices
}

// Reconcile implements reconcile.Reconciler.
func (r *NetworkPolicyReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	if !r.Guard.Writable() {
		return ctrl.Result{RequeueAfter: pausedRetry}, nil
	}
	virtual, host := &networkingv1.NetworkPolicy{}, &networkingv1.NetworkPolicy{}
	exists, found, err := pair(ctx, r.Cluster, r.Virtual, r.Host, req, virtual, host)
	if err != nil {
		return ctrl.Result{}, err
	}
	if !exists || !virtual.DeletionTimestamp.IsZero() || !validIdentity(virtual) {
		r.notices.forget(req.NamespacedName)
		r.refused.forget(req.NamespacedName)
		if !found || !r.Cluster.owns(host) {
			return ctrl.Result{}, nil
		}
		return ctrl.Result{}, r.Guard.removeDerived(ctx, host)
	}
	if found && !r.Cluster.matches(host, virtual) {
		return again(host, r.Cluster, func() error { return r.Guard.removeDerived(ctx, host) })
	}
	namespaces := &corev1.NamespaceList{}
	if err := r.Virtual.List(ctx, namespaces); err != nil {
		return ctrl.Result{}, err
	}
	cluster, err := r.Cluster.withEgress(ctx, r.Host)
	if err != nil {
		return ctrl.Result{}, err
	}
	desired, problems := translate.NetworkPolicy(virtual, namespaces.Items, cluster.options())
	result := ctrl.Result{}
	if len(problems) > 0 {
		markUnsynced(ctx)
		result.RequeueAfter = noticePeriod
		note := "these parts allow nothing: " + problems.ToAggregate().Error()
		if r.notices.first(virtual, note, r.Now()) {
			r.Events.Eventf(virtual, nil, corev1.EventTypeWarning, reasonPolicy, "Sync", "%s", shorten(note, 1000))
		}
	}
	if found {
		updated := host.DeepCopy()
		updated.Spec = desired.Spec
		if !equality.Semantic.DeepEqual(host.Spec, updated.Spec) {
			err = r.Host.Patch(ctx, updated, client.MergeFrom(host))
		}
	} else {
		err = r.Host.Create(ctx, desired)
	}
	if err == nil {
		r.refused.forget(req.NamespacedName)
		return result, nil
	}
	if (refusedByHost(err) || isDelayed(err)) && found && len(host.Spec.Ingress)+len(host.Spec.Egress) > 0 {
		// The admission policy can learn a new allowance a moment after the syncer.
		if !isDelayed(err) && r.refused.first(virtual, "", r.Now()) {
			markUnsynced(ctx)
			return ctrl.Result{RequeueAfter: time.Second}, nil
		}
		// The old rules must not outlive the policy that they came from.
		closed := host.DeepCopy()
		closed.Spec.Ingress, closed.Spec.Egress = nil, nil
		if err := r.Host.Patch(urgent(ctx), closed, client.MergeFrom(host)); err != nil {
			return ctrl.Result{}, err
		}
	}
	return refusedObject(ctx, r.Events, virtual, err)
}

// pair reads a virtual object and its host object live.
func pair(ctx context.Context, c Cluster, virtualSide, hostSide Side, req ctrl.Request, virtual, host client.Object) (exists, found bool, err error) {
	if exists, err = live(ctx, virtualSide.Live, req.Namespace, req.Name, virtual); err != nil {
		return false, false, err
	}
	found, err = live(ctx, hostSide.Live, c.workload(), translate.HostName(req.Namespace, req.Name), host)
	return exists, found, err
}

// again removes a host object of an earlier virtual one with the same name and looks once more.
func again(host client.Object, c Cluster, remove func() error) (ctrl.Result, error) {
	if !c.owns(host) {
		return ctrl.Result{}, fmt.Errorf("%s belongs to somebody else", host.GetName())
	}
	return ctrl.Result{RequeueAfter: time.Second}, remove()
}

// refusedByHost reports whether the host will not take an object as it is.
func refusedByHost(err error) bool {
	return apierrors.IsForbidden(err) || apierrors.IsInvalid(err) || tooLarge(err)
}

// tooLarge knows the limit of the API server and the two of its database, which have no status code of their own.
func tooLarge(err error) bool {
	return apierrors.IsRequestEntityTooLargeError(err) || strings.Contains(err.Error(), "request is too large") || strings.Contains(err.Error(), "message larger than max")
}

// refusedObject reports a refusal of the host or a write that waits for its turn, and returns every other error.
func refusedObject(ctx context.Context, recorder events.EventRecorder, virtual client.Object, err error) (ctrl.Result, error) {
	if wait, ok := later(ctx, err); ok {
		recorder.Eventf(virtual, nil, corev1.EventTypeWarning, reasonDelayed, "Sync", "%s", noteDelayed)
		return ctrl.Result{RequeueAfter: wait}, nil
	}
	if err == nil || !refusedByHost(err) {
		return ctrl.Result{}, err
	}
	markUnsynced(ctx)
	reason, message := refusal(err)
	log.FromContext(ctx).Info("The host refused an object", "error", shorten(err.Error(), 1000))
	recorder.Eventf(virtual, nil, corev1.EventTypeWarning, reason, "Sync", "%s", shorten(message, 1000))
	return ctrl.Result{RequeueAfter: budgetRetry}, nil
}

// removeDerived deletes a host NetworkPolicy, EndpointSlice or HTTPRoute whose virtual object is gone. They hold no data, and one
// that stays would keep traffic open, so they are the exception to the rule about absent objects. The database must be
// the known one all the same.
func (g *Guard) removeDerived(ctx context.Context, host client.Object) error {
	if host.GetAnnotations()[translate.AnnotationUID] == "" || host.GetLabels()[names.LabelClusterUID] != g.Cluster.UID {
		return fmt.Errorf("%s was not made by the syncer", host.GetName())
	}
	if err := g.Verify(ctx); err != nil {
		return err
	}
	uid := host.GetUID()
	return client.IgnoreNotFound(g.Host.Delete(ctx, host, client.Preconditions{UID: &uid}))
}

func podAddresses(obj client.Object) []string {
	var out []string
	for _, ip := range obj.(*corev1.Pod).Status.PodIPs {
		out = append(out, ip.IP)
	}
	return out
}

func sliceAddresses(obj client.Object) []string {
	var out []string
	for _, e := range obj.(*discoveryv1.EndpointSlice).Endpoints {
		out = append(out, e.Addresses...)
	}
	slices.Sort(out)
	return slices.Compact(out)
}
