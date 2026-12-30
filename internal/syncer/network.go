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

func (r *EndpointSliceReconciler) withoutSelector(ctx context.Context, namespace, name string) (bool, error) {
	service := &corev1.Service{}
	if err := r.Virtual.Get(ctx, client.ObjectKey{Namespace: namespace, Name: name}, service); err != nil {
		return false, client.IgnoreNotFound(err)
	}
	return translate.NeedsHostService(service) && len(service.Spec.Selector) == 0 && service.DeletionTimestamp.IsZero(), nil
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

	notices notices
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
	desired, problems := translate.NetworkPolicy(virtual, namespaces.Items, r.Cluster.options())
	result := ctrl.Result{}
	if len(problems) > 0 {
		markUnsynced(ctx)
		result.RequeueAfter = noticePeriod
		note := "these peers allow nothing: " + problems.ToAggregate().Error()
		if r.notices.first(virtual, note, r.Now()) {
			r.Events.Eventf(virtual, nil, corev1.EventTypeWarning, reasonPolicy, "Sync", "%s", shorten(note, 1000))
		}
	}
	if found {
		updated := host.DeepCopy()
		updated.Spec = desired.Spec
		if equality.Semantic.DeepEqual(host.Spec, updated.Spec) {
			return result, nil
		}
		err = r.Host.Patch(ctx, updated, client.MergeFrom(host))
	} else {
		err = r.Host.Create(ctx, desired)
	}
	if err != nil {
		return refusedObject(ctx, r.Events, virtual, err)
	}
	return result, nil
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

// refusedObject reports a refusal of the host and returns every other error.
func refusedObject(ctx context.Context, recorder events.EventRecorder, virtual client.Object, err error) (ctrl.Result, error) {
	if !apierrors.IsForbidden(err) && !apierrors.IsInvalid(err) {
		return ctrl.Result{}, err
	}
	markUnsynced(ctx)
	reason, message := refusal(err)
	log.FromContext(ctx).Info("The host refused an object", "error", shorten(err.Error(), 1000))
	recorder.Eventf(virtual, nil, corev1.EventTypeWarning, reason, "Sync", "%s", shorten(message, 1000))
	return ctrl.Result{RequeueAfter: budgetRetry}, nil
}

// removeDerived deletes a host NetworkPolicy or EndpointSlice whose virtual object is gone. They hold no data, and one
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
