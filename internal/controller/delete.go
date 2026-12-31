// Copyright The FastCluster Authors.
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"errors"
	"slices"
	"strings"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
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

// revokeWait is the time between the end of the rights of a syncer and the look that counts its Pods. An API server learns
// from a watch that a binding is gone, so for a moment it can let a request through.
const revokeWait = 3 * time.Second

// delete removes the host side of a cluster and then its finalizer.
func (r *Reconciler) delete(ctx context.Context, before, vc *v1alpha1.VirtualCluster) (ctrl.Result, error) {
	r.badActivity.Delete(vc.UID)
	r.narrowed.Delete(vc.UID)
	if !controllerutil.ContainsFinalizer(vc, names.Finalizer) {
		return ctrl.Result{}, nil
	}
	message := ""
	if known := meta.FindStatusCondition(vc.Status.Conditions, v1alpha1.ConditionReady); known != nil && known.Reason == "Deleting" {
		message = known.Message
	}
	vc.Status.Phase = v1alpha1.PhaseDeleting
	setCondition(vc, v1alpha1.ConditionReady, false, "Deleting", message)
	if err := r.writeStatus(ctx, before, vc); err != nil {
		return ctrl.Result{}, err
	}

	var waits []string
	var failures []error
	// The control plane goes first, so nothing recreates workloads.
	for _, name := range []string{names.SystemNamespace(vc.Name), names.WorkloadNamespace(vc.Name)} {
		wait, err := r.deleteNamespace(ctx, vc, name)
		if err != nil {
			failures = append(failures, err)
		}
		if wait != "" {
			waits = append(waits, "namespace "+name+": "+wait)
		}
	}
	if err := errors.Join(failures...); err != nil {
		return ctrl.Result{}, err
	}
	before = vc.DeepCopy()
	if len(waits) > 0 {
		setCondition(vc, v1alpha1.ConditionReady, false, "Deleting", strings.Join(waits, "; "))
		return ctrl.Result{RequeueAfter: retryPeriod}, r.writeStatus(ctx, before, vc)
	}
	controllerutil.RemoveFinalizer(vc, names.Finalizer)
	err := r.Patch(ctx, vc, client.MergeFromWithOptions(before, client.MergeFromWithOptimisticLock{}))
	return ctrl.Result{}, client.IgnoreNotFound(err)
}

// deleteNamespace returns what the deletion waits for, or nothing when the namespace is gone, retained, or not ours.
func (r *Reconciler) deleteNamespace(ctx context.Context, vc *v1alpha1.VirtualCluster, name string) (string, error) {
	const going = "it is being deleted"
	ns := &corev1.Namespace{}
	if err := r.APIReader.Get(ctx, client.ObjectKey{Name: name}, ns); err != nil {
		return "", client.IgnoreNotFound(err)
	}
	if ns.Labels[names.LabelClusterUID] != string(vc.UID) || ns.Labels[names.LabelRetained] == "true" {
		return "", nil
	}
	if !ns.DeletionTimestamp.IsZero() {
		return going, nil
	}
	if vc.Spec.DeletionPolicy.PersistentVolumeClaims != v1alpha1.Delete {
		volumes := &metav1.PartialObjectMetadataList{}
		volumes.SetGroupVersionKind(corev1.SchemeGroupVersion.WithKind("PersistentVolumeClaimList"))
		if err := r.APIReader.List(ctx, volumes, client.InNamespace(name), client.Limit(1)); err != nil {
			return "", err
		}
		if len(volumes.Items) > 0 {
			return r.retainNamespace(ctx, vc, ns)
		}
	}
	if name == names.WorkloadNamespace(vc.Name) {
		if wait, err := r.stopWorkload(ctx, vc, ns); err != nil || wait != "" {
			return wait, err
		}
	}
	err := r.Delete(ctx, ns, client.Preconditions{UID: &ns.UID})
	if apierrors.IsNotFound(err) {
		return "", nil
	}
	return going, err
}

// stopWorkload shortens the time that developer Pods get to stop, and returns what it waits for until they have stopped. The
// namespace goes after them: its deletion takes the rights of the operator away, and the namespace controller of the host plans
// its next look by the time that the Pods in it ask for, also when they stop earlier.
func (r *Reconciler) stopWorkload(ctx context.Context, vc *v1alpha1.VirtualCluster, ns *corev1.Namespace) (string, error) {
	if err := r.bindOperator(ctx, vc, ns.Name); err != nil {
		return "", err
	}
	wait, err := r.revokeSyncer(ctx, vc, ns)
	if err != nil {
		return "", err
	}
	if err := r.stopPods(ctx, ns.Name); err != nil || wait != "" {
		return wait, err
	}
	return r.podsLeft(ctx, ns.Name)
}

// podsLeft names a few of the Pods that a namespace still has.
func (r *Reconciler) podsLeft(ctx context.Context, namespace string) (string, error) {
	const few = 3
	pods := &metav1.PartialObjectMetadataList{}
	pods.SetGroupVersionKind(corev1.SchemeGroupVersion.WithKind("PodList"))
	if err := r.APIReader.List(ctx, pods, client.InNamespace(namespace), client.Limit(few+1)); err != nil || len(pods.Items) == 0 {
		return "", err
	}
	var left []string
	for _, pod := range pods.Items[:min(few, len(pods.Items))] {
		left = append(left, pod.Name)
	}
	text := "Pods are stopping: " + strings.Join(left, ", ")
	if len(pods.Items) > few {
		text += " and more"
	}
	return text, nil
}

// revokeSyncer takes the rights of the syncer in this namespace away. In the workload namespace it returns a reason to wait
// until revokeWait has passed. The namespace keeps the time, because the removed binding itself starts the next look at once,
// and another process of the operator may do that look.
func (r *Reconciler) revokeSyncer(ctx context.Context, vc *v1alpha1.VirtualCluster, ns *corev1.Namespace) (string, error) {
	bindings := controlplane.SyncerBindings(vc)
	i := slices.IndexFunc(bindings, func(b *rbacv1.RoleBinding) bool { return b.Namespace == ns.Name })
	if i < 0 {
		return "", nil
	}
	err := r.APIReader.Get(ctx, client.ObjectKeyFromObject(bindings[i]), &rbacv1.RoleBinding{})
	if client.IgnoreNotFound(err) != nil {
		return "", err
	}
	bound := err == nil
	if bound {
		if err := r.DeleteAllOf(ctx, &rbacv1.RoleBinding{}, client.InNamespace(ns.Name), client.MatchingFields{metav1.ObjectNameField: bindings[i].Name}); err != nil {
			return "", err
		}
	}
	if ns.Name != names.WorkloadNamespace(vc.Name) {
		return "", nil
	}
	const wait = "the rights of the syncer end"
	now := r.Now()
	since, err := time.Parse(time.RFC3339Nano, ns.Annotations[names.AnnotationSyncerRevoked])
	if bound || err != nil || since.After(now) {
		before := ns.DeepCopy()
		ns.Annotations = merge(ns.Annotations, map[string]string{names.AnnotationSyncerRevoked: now.UTC().Format(time.RFC3339Nano)})
		return wait, r.Patch(ctx, ns, client.MergeFrom(before))
	}
	if now.Sub(since) < revokeWait {
		return wait, nil
	}
	return "", nil
}

// stopPods deletes every Pod of a namespace. The API server only ever shortens the time of a Pod that is stopping already.
func (r *Reconciler) stopPods(ctx context.Context, namespace string) error {
	return r.DeleteAllOf(ctx, &corev1.Pod{}, client.InNamespace(namespace), client.GracePeriodSeconds(stopGrace))
}

// retainNamespace removes everything except the volumes and the isolation around them, and returns what it waits for.
func (r *Reconciler) retainNamespace(ctx context.Context, vc *v1alpha1.VirtualCluster, ns *corev1.Namespace) (string, error) {
	// Only here: the other namespace may be gone already.
	if err := r.bindOperator(ctx, vc, ns.Name); err != nil {
		return "", err
	}
	in := client.InNamespace(ns.Name)
	background := client.PropagationPolicy(metav1.DeletePropagationBackground)
	wait, err := r.revokeSyncer(ctx, vc, ns)
	if err != nil {
		return "", err
	}
	for _, obj := range []client.Object{&appsv1.StatefulSet{}, &appsv1.Deployment{}} {
		if err := r.DeleteAllOf(ctx, obj, in, background); err != nil {
			return "", err
		}
	}
	if err := r.stopPods(ctx, ns.Name); err != nil || wait != "" {
		return wait, err
	}
	if wait, err := r.podsLeft(ctx, ns.Name); err != nil || wait != "" {
		return wait, err
	}
	if ns.Name == names.SystemNamespace(vc.Name) {
		// Later the operator has no rights there any more.
		if err := r.removeAPIRoute(ctx, vc); err != nil {
			return "", err
		}
	}
	if err := r.deleteRoutes(ctx, ns.Name); err != nil {
		return "", err
	}
	// The binding goes last, because the operator deletes the others with its rights.
	for _, obj := range []client.Object{&corev1.Service{}, &corev1.Secret{}, &corev1.ConfigMap{}, &rbacv1.RoleBinding{}} {
		if err := r.DeleteAllOf(ctx, obj, in); err != nil {
			return "", err
		}
	}
	before := ns.DeepCopy()
	ns.Labels[names.LabelRetained] = "true"
	ns.Annotations = merge(ns.Annotations, map[string]string{names.AnnotationOwner: string(vc.Spec.Owner.Kind) + "/" + vc.Spec.Owner.Name})
	delete(ns.Annotations, names.AnnotationSyncerRevoked)
	return "", r.Patch(ctx, ns, client.MergeFrom(before))
}
