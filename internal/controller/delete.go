// Copyright The FastCluster Authors.
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"errors"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	"github.com/frans-hub-io/fastcluster/api/v1alpha1"
	"github.com/frans-hub-io/fastcluster/internal/names"
)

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
	err := r.Delete(ctx, ns, client.Preconditions{UID: &ns.UID})
	return apierrors.IsNotFound(err), client.IgnoreNotFound(err)
}

// retainNamespace removes everything except the volumes and the isolation around them.
func (r *Reconciler) retainNamespace(ctx context.Context, vc *v1alpha1.VirtualCluster, ns *corev1.Namespace) (bool, error) {
	// Only here: the other namespace may be gone already.
	if err := r.bindOperator(ctx, vc, ns.Name); err != nil {
		return false, err
	}
	in := client.InNamespace(ns.Name)
	background := client.PropagationPolicy(metav1.DeletePropagationBackground)
	for _, obj := range []client.Object{&appsv1.StatefulSet{}, &appsv1.Deployment{}, &corev1.Pod{}} {
		if err := r.DeleteAllOf(ctx, obj, in, background); err != nil {
			return false, err
		}
	}
	pods := &metav1.PartialObjectMetadataList{}
	pods.SetGroupVersionKind(corev1.SchemeGroupVersion.WithKind("PodList"))
	if err := r.APIReader.List(ctx, pods, in, client.Limit(1)); err != nil {
		return false, err
	}
	if len(pods.Items) > 0 {
		return false, nil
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
