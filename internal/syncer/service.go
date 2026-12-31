// Copyright The FastCluster Authors.
// SPDX-License-Identifier: Apache-2.0

package syncer

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	"github.com/frans-hub-io/fastcluster/internal/translate"
)

const (
	reasonAddress  = "ServiceAddressConflict"
	reasonSelector = "ServiceSelectorRemoved"
)

// ServiceReconciler confirms what the webhook reserved and follows later changes.
type ServiceReconciler struct {
	Cluster       Cluster
	Host, Virtual Side
	Guard         *Guard
	Events        events.EventRecorder
	Now           func() time.Time
}

// Reconcile implements reconcile.Reconciler.
func (r *ServiceReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	if !r.Guard.Writable() {
		return ctrl.Result{RequeueAfter: pausedRetry}, nil
	}
	virtual := &corev1.Service{}
	exists, err := live(ctx, r.Virtual.Live, req.Namespace, req.Name, virtual)
	if err != nil {
		return ctrl.Result{}, err
	}
	hosts, err := hostServices(ctx, r.Host.Live, r.Cluster, req.Namespace, req.Name)
	if err != nil {
		return ctrl.Result{}, err
	}
	host := &corev1.Service{}
	if exists {
		if !validIdentity(virtual) {
			return ctrl.Result{}, nil
		}
		// Two requests at one time, or a request after a failed one, can leave a reservation under the other name.
		i := slices.IndexFunc(hosts, func(h *corev1.Service) bool {
			return r.Cluster.matches(h, virtual) || pending(h) && h.Spec.ClusterIP == virtual.Spec.ClusterIP
		})
		if len(hosts) > 0 {
			host = hosts[max(i, 0)]
			hosts = slices.Delete(hosts, max(i, 0), max(i, 0)+1)
		}
	}
	result := ctrl.Result{}
	for _, other := range hosts {
		if !r.Cluster.owns(other) {
			continue
		}
		later, err := r.expire(ctx, other)
		if err != nil {
			return ctrl.Result{}, err
		}
		result = sooner(result, later)
	}
	if !exists {
		return result, nil
	}
	later, err := r.follow(ctx, virtual, host, host.Name != "")
	return sooner(result, later), err
}

func sooner(a, b ctrl.Result) ctrl.Result {
	if a.RequeueAfter == 0 || b.RequeueAfter > 0 && b.RequeueAfter < a.RequeueAfter {
		return b
	}
	return a
}

// hostServices reads the host Services that a virtual one can have. There is one at most, except for reservations.
func hostServices(ctx context.Context, reader client.Reader, c Cluster, namespace, name string) (out []*corev1.Service, err error) {
	for _, selector := range []bool{true, false} {
		host := &corev1.Service{}
		found, err := live(ctx, reader, c.workload(), translate.ServiceName(namespace, name, selector), host)
		if err != nil {
			return nil, err
		}
		if found {
			out = append(out, host)
		}
	}
	return out, nil
}

// follow brings the host Service in line with the virtual one.
func (r *ServiceReconciler) follow(ctx context.Context, virtual, host *corev1.Service, found bool) (ctrl.Result, error) {
	if found && !r.Cluster.owns(host) {
		r.event(ctx, virtual, reasonConflict, "the name is taken on the host")
		return ctrl.Result{RequeueAfter: budgetRetry}, nil
	}
	if found && pending(host) && host.Spec.ClusterIP == virtual.Spec.ClusterIP {
		if err := r.confirm(ctx, virtual, host); err != nil {
			return ctrl.Result{}, err
		}
	}
	matches := found && r.Cluster.matches(host, virtual)

	switch {
	case !virtual.DeletionTimestamp.IsZero():
		if matches {
			return ctrl.Result{}, r.remove(ctx, virtual, host, true)
		}
		return ctrl.Result{}, r.finalize(ctx, virtual, false)
	case !translate.NeedsHostService(virtual):
		if matches {
			return ctrl.Result{}, r.remove(ctx, virtual, host, false)
		}
		return ctrl.Result{}, r.finalize(ctx, virtual, false)
	case !found:
		return r.recreate(ctx, virtual)
	case !matches:
		if pending(host) {
			r.event(ctx, virtual, reasonAddress, "a webhook changed the address that the cluster chose; delete the Service and fix the webhook")
			return r.expire(ctx, host)
		}
		r.event(ctx, virtual, reasonConflict, "the host keeps a Service of this name from an earlier state of the cluster")
		return ctrl.Result{RequeueAfter: budgetRetry}, nil
	}
	if err := r.finalize(ctx, virtual, true); err != nil {
		return ctrl.Result{}, err
	}
	if host.Spec.ClusterIP != virtual.Spec.ClusterIP {
		r.event(ctx, virtual, reasonAddress, "the address differs from the one on the host")
	}
	desired, _ := translate.Service(virtual, r.Cluster.options())
	updated := host.DeepCopy()
	copyService(updated, desired)
	result := ctrl.Result{}
	if len(virtual.Spec.Selector) == 0 && !translate.TakesSlices(updated) {
		r.event(ctx, virtual, reasonSelector, "a Service that was created with a selector gets no endpoints without one; set a selector or create the Service again")
		result.RequeueAfter = budgetRetry
	}
	if equality.Semantic.DeepEqual(host.Spec, updated.Spec) {
		return result, nil
	}
	if err := r.Host.Patch(ctx, updated, client.MergeFrom(host)); err != nil {
		return refusedObject(ctx, r.Events, virtual, err)
	}
	return result, nil
}

func pending(host *corev1.Service) bool {
	return host.Annotations[AnnotationPending] != "" && host.Annotations[translate.AnnotationUID] == ""
}

func (r *ServiceReconciler) confirm(ctx context.Context, virtual, host *corev1.Service) error {
	updated := host.DeepCopy()
	updated.Annotations[translate.AnnotationUID] = string(virtual.UID)
	delete(updated.Annotations, AnnotationPending)
	if err := r.Host.Patch(urgent(ctx), updated, client.MergeFromWithOptions(host, client.MergeFromWithOptimisticLock{})); err != nil {
		return err
	}
	if _, ignored := translate.Service(virtual, r.Cluster.options()); len(ignored) > 0 {
		r.Events.Eventf(virtual, nil, corev1.EventTypeNormal, reasonIgnored, "Sync", "%s",
			"these fields have no effect, the Service is reachable only inside the cluster: "+strings.Join(ignored, ", "))
	}
	updated.DeepCopyInto(host)
	return nil
}

// expire removes a reservation whose Service was never stored. It holds no data. Anything else is held.
func (r *ServiceReconciler) expire(ctx context.Context, host *corev1.Service) (ctrl.Result, error) {
	if !pending(host) {
		log.FromContext(ctx).Info("Holding a host Service without a virtual Service", "hostService", host.Name)
		return ctrl.Result{}, nil
	}
	since, err := time.Parse(time.RFC3339, host.Annotations[AnnotationPending])
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("host Service %s: %w", host.Name, err)
	}
	if left := pendingLimit - r.Now().Sub(since); left > 0 {
		return ctrl.Result{RequeueAfter: left + time.Second}, nil
	}
	if err := r.Guard.Verify(ctx); err != nil {
		return ctrl.Result{}, err
	}
	err = r.Host.Delete(ctx, host, client.Preconditions{UID: &host.UID, ResourceVersion: &host.ResourceVersion})
	return ctrl.Result{}, client.IgnoreNotFound(err)
}

// remove deletes the host Service. The finalizer goes when the host reports that the Service is gone.
func (r *ServiceReconciler) remove(ctx context.Context, virtual, host *corev1.Service, deleting bool) error {
	if !host.DeletionTimestamp.IsZero() {
		return nil
	}
	current := &corev1.Service{}
	if err := r.Guard.mayDelete(ctx, host, virtual, current, func() bool {
		return !current.DeletionTimestamp.IsZero() || !deleting && !translate.NeedsHostService(current)
	}); err != nil {
		return err
	}
	return client.IgnoreNotFound(r.Host.Delete(ctx, host, client.Preconditions{UID: &host.UID}))
}

// finalize adds or removes our finalizer through the status subresource.
func (r *ServiceReconciler) finalize(ctx context.Context, virtual *corev1.Service, present bool) error {
	return setFinalizer(ctx, r.Virtual, virtual, &corev1.Service{}, present)
}

func setFinalizer(ctx context.Context, side Side, virtual, target client.Object, present bool) error {
	if slices.Contains(virtual.GetFinalizers(), Finalizer) == present || present && !virtual.GetDeletionTimestamp().IsZero() {
		return nil
	}
	metadata := map[string]any{"uid": virtual.GetUID()}
	if present {
		metadata["finalizers"] = []string{Finalizer}
	} else {
		metadata["$deleteFromPrimitiveList/finalizers"] = []string{Finalizer}
	}
	data, err := json.Marshal(map[string]any{"metadata": metadata})
	if err != nil {
		return err
	}
	target.SetNamespace(virtual.GetNamespace())
	target.SetName(virtual.GetName())
	return client.IgnoreNotFound(side.Status().Patch(ctx, target, client.RawPatch(types.StrategicMergePatchType, data)))
}

// recreate restores a lost host Service. Its address is fixed by the virtual one.
func (r *ServiceReconciler) recreate(ctx context.Context, virtual *corev1.Service) (ctrl.Result, error) {
	if virtual.Spec.ClusterIP == "" {
		return ctrl.Result{}, nil
	}
	if err := r.finalize(ctx, virtual, true); err != nil {
		return ctrl.Result{}, err
	}
	host, _ := translate.Service(virtual, r.Cluster.options())
	host.Spec.ClusterIP, host.Spec.ClusterIPs = virtual.Spec.ClusterIP, virtual.Spec.ClusterIPs
	err := r.Host.Create(ctx, host)
	if apierrors.IsInvalid(err) || apierrors.IsForbidden(err) {
		log.FromContext(ctx).Info("The host refused a Service", "error", shorten(err.Error(), 1000))
		r.event(ctx, virtual, reasonAddress, "the address is not available on the host; create the Service again")
		return ctrl.Result{RequeueAfter: budgetRetry}, nil
	}
	return ctrl.Result{}, err
}

func (r *ServiceReconciler) event(ctx context.Context, virtual *corev1.Service, reason, note string) {
	markUnsynced(ctx)
	r.Events.Eventf(virtual, nil, corev1.EventTypeWarning, reason, "Sync", "%s", note)
}

// serviceLinks writes the service link variables of a namespace before a Pod reads them. Variables that were read after
// the creation of the Pod are new enough, as in syncCopies.
func (r *PodReconciler) serviceLinks(ctx context.Context, namespace string, since metav1.Time) (string, error) {
	name, key := translate.ServiceLinksName(namespace), copyKey("ConfigMap", client.ObjectKey{Namespace: namespace})
	if last, ok := r.copies.Load(key); ok && last.(copied).newer(since) {
		return name, nil
	}
	read := r.Now()
	services := &corev1.ServiceList{}
	if err := r.Virtual.List(ctx, services, client.InNamespace(namespace)); err != nil {
		return "", err
	}
	links := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Namespace: r.Cluster.workload(), Name: name, Labels: r.Cluster.labels(), Annotations: map[string]string{translate.AnnotationNamespace: namespace}},
		Data:       translate.ServiceLinks(services.Items),
	}
	err := r.applyData(ctx, links)
	if err == nil {
		r.copies.Store(key, copied{read: read})
	}
	return name, err
}
