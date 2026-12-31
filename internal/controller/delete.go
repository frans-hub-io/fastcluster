// Copyright The FastCluster Authors.
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"errors"
	"slices"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	"github.com/frans-hub-io/fastcluster/api/v1alpha1"
	"github.com/frans-hub-io/fastcluster/internal/controlplane"
	"github.com/frans-hub-io/fastcluster/internal/names"
)

// stopGrace is how many seconds the Pods of a deleted cluster get to stop, whatever they ask for themselves.
const stopGrace = 30

// delete removes the host side of a cluster and then its finalizer.
func (r *Reconciler) delete(ctx context.Context, before, vc *v1alpha1.VirtualCluster) (ctrl.Result, error) {
	r.badActivity.Delete(vc.UID)
	r.narrowed.Delete(vc.UID)
	if !controllerutil.ContainsFinalizer(vc, names.Finalizer) {
		return ctrl.Result{}, nil
	}
	vc.Status.Phase = v1alpha1.PhaseDeleting
	setCondition(vc, v1alpha1.ConditionReady, false, "Deleting", "")
	if err := r.writeStatus(ctx, before, vc); err != nil {
		return ctrl.Result{}, err
	}

	done := true
	var failures []error
	// The control plane goes first, so nothing recreates workloads.
	for _, name := range []string{names.SystemNamespace(vc.Name), names.WorkloadNamespace(vc.Name)} {
		finished, err := r.deleteNamespace(ctx, vc, name)
		if err != nil {
			failures = append(failures, err)
		}
		done = done && finished
	}
	if err := errors.Join(failures...); err != nil {
		return ctrl.Result{}, err
	}
	if !done {
		return ctrl.Result{RequeueAfter: retryPeriod}, nil
	}
	before = vc.DeepCopy()
	controllerutil.RemoveFinalizer(vc, names.Finalizer)
	err := r.Patch(ctx, vc, client.MergeFromWithOptions(before, client.MergeFromWithOptimisticLock{}))
	return ctrl.Result{}, client.IgnoreNotFound(err)
}

// deleteNamespace reports whether the namespace is gone, retained, or not ours.
func (r *Reconciler) deleteNamespace(ctx context.Context, vc *v1alpha1.VirtualCluster, name string) (bool, error) {
	ns := &corev1.Namespace{}
	if err := r.APIReader.Get(ctx, client.ObjectKey{Name: name}, ns); err != nil {
		return apierrors.IsNotFound(err), client.IgnoreNotFound(err)
	}
	if ns.Labels[names.LabelClusterUID] != string(vc.UID) || ns.Labels[names.LabelRetained] == "true" {
		return true, nil
	}
	if !ns.DeletionTimestamp.IsZero() {
		return false, nil
	}
	if vc.Spec.DeletionPolicy.PersistentVolumeClaims != v1alpha1.Delete {
		volumes := &metav1.PartialObjectMetadataList{}
		volumes.SetGroupVersionKind(corev1.SchemeGroupVersion.WithKind("PersistentVolumeClaimList"))
		if err := r.APIReader.List(ctx, volumes, client.InNamespace(name), client.Limit(1)); err != nil {
			return false, err
		}
		if len(volumes.Items) > 0 {
			return r.retainNamespace(ctx, vc, ns)
		}
	}
	if name == names.WorkloadNamespace(vc.Name) {
		if stopped, err := r.stopWorkload(ctx, vc, name); err != nil || !stopped {
			return false, err
		}
	}
	err := r.Delete(ctx, ns, client.Preconditions{UID: &ns.UID})
	return apierrors.IsNotFound(err), client.IgnoreNotFound(err)
}

// stopWorkload shortens the time that developer Pods get to stop, and reports whether they have stopped. The namespace goes
// after them: its deletion takes the rights of the operator away, and the namespace controller of the host plans its next look
// by the time that the Pods in it ask for, also when they stop earlier. The syncer loses its right to create Pods first, and
// the Pods are counted with the next look, when none can be new any more.
func (r *Reconciler) stopWorkload(ctx context.Context, vc *v1alpha1.VirtualCluster, namespace string) (bool, error) {
	if err := r.bindOperator(ctx, vc, namespace); err != nil {
		return false, err
	}
	revoked, err := r.revokeSyncer(ctx, vc, namespace)
	if err != nil {
		return false, err
	}
	if err := r.stopPods(ctx, namespace); err != nil || revoked {
		return false, err
	}
	return r.noPods(ctx, namespace)
}

func (r *Reconciler) noPods(ctx context.Context, namespace string) (bool, error) {
	pods := &metav1.PartialObjectMetadataList{}
	pods.SetGroupVersionKind(corev1.SchemeGroupVersion.WithKind("PodList"))
	err := r.APIReader.List(ctx, pods, client.InNamespace(namespace), client.Limit(1))
	return err == nil && len(pods.Items) == 0, err
}

// revokeSyncer takes the rights of the syncer in this namespace away and reports whether it still had them.
func (r *Reconciler) revokeSyncer(ctx context.Context, vc *v1alpha1.VirtualCluster, namespace string) (bool, error) {
	bindings := controlplane.SyncerBindings(vc)
	i := slices.IndexFunc(bindings, func(b *rbacv1.RoleBinding) bool { return b.Namespace == namespace })
	if i < 0 {
		return false, nil
	}
	if err := r.APIReader.Get(ctx, client.ObjectKeyFromObject(bindings[i]), &rbacv1.RoleBinding{}); err != nil {
		return false, client.IgnoreNotFound(err)
	}
	return true, r.DeleteAllOf(ctx, &rbacv1.RoleBinding{}, client.InNamespace(namespace), client.MatchingFields{metav1.ObjectNameField: bindings[i].Name})
}

// stopPods deletes every Pod of a namespace. The API server only ever shortens the time of a Pod that is stopping already.
func (r *Reconciler) stopPods(ctx context.Context, namespace string) error {
	return r.DeleteAllOf(ctx, &corev1.Pod{}, client.InNamespace(namespace), client.GracePeriodSeconds(stopGrace))
}

// retainNamespace removes everything except the volumes and the isolation around them.
func (r *Reconciler) retainNamespace(ctx context.Context, vc *v1alpha1.VirtualCluster, ns *corev1.Namespace) (bool, error) {
	// Only here: the other namespace may be gone already.
	if err := r.bindOperator(ctx, vc, ns.Name); err != nil {
		return false, err
	}
	in := client.InNamespace(ns.Name)
	background := client.PropagationPolicy(metav1.DeletePropagationBackground)
	revoked, err := r.revokeSyncer(ctx, vc, ns.Name)
	if err != nil {
		return false, err
	}
	for _, obj := range []client.Object{&appsv1.StatefulSet{}, &appsv1.Deployment{}} {
		if err := r.DeleteAllOf(ctx, obj, in, background); err != nil {
			return false, err
		}
	}
	if err := r.stopPods(ctx, ns.Name); err != nil {
		return false, err
	}
	if revoked && ns.Name == names.WorkloadNamespace(vc.Name) {
		// The Pods are counted with the next look, when no Pod can be new any more.
		return false, nil
	}
	if stopped, err := r.noPods(ctx, ns.Name); err != nil || !stopped {
		return false, err
	}
	if ns.Name == names.SystemNamespace(vc.Name) {
		// Later the operator has no rights there any more.
		if err := r.removeAPIRoute(ctx, vc); err != nil {
			return false, err
		}
	}
	if err := r.deleteRoutes(ctx, ns.Name); err != nil {
		return false, err
	}
	// The binding goes last, because the operator deletes the others with its rights.
	for _, obj := range []client.Object{&corev1.Service{}, &corev1.Secret{}, &corev1.ConfigMap{}, &rbacv1.RoleBinding{}} {
		if err := r.DeleteAllOf(ctx, obj, in); err != nil {
			return false, err
		}
	}
	before := ns.DeepCopy()
	ns.Labels[names.LabelRetained] = "true"
	ns.Annotations = merge(ns.Annotations, map[string]string{names.AnnotationOwner: string(vc.Spec.Owner.Kind) + "/" + vc.Spec.Owner.Name})
	if err := r.Patch(ctx, ns, client.MergeFrom(before)); err != nil {
		return false, err
	}
	return true, nil
}
