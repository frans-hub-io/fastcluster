// Copyright The FastCluster Authors.
// SPDX-License-Identifier: Apache-2.0

package syncer

import (
	"context"
	"fmt"
	"slices"

	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/validation/field"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	"github.com/frans-hub-io/fastcluster/internal/names"
	"github.com/frans-hub-io/fastcluster/internal/translate"
)

const (
	// Provisioner is the provisioner name of the StorageClass copies. Nothing in the virtual cluster has this name.
	Provisioner = "fastcluster.franshub.io"

	annotationDefaultClass = "storageclass.kubernetes.io/is-default-class"
	finalizerInUse         = "kubernetes.io/pvc-protection"

	reasonVolumeLost  = "VolumeLost"
	reasonVolumeInUse = "VolumeInUse"
)

// ClaimReconciler gives a virtual PersistentVolumeClaim a volume of the host.
type ClaimReconciler struct {
	Cluster       Cluster
	Host, Virtual Side
	Guard         *Guard
	Events        events.EventRecorder
}

// Reconcile implements reconcile.Reconciler. Data is at stake here, so every decision uses live reads.
func (r *ClaimReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	if !r.Guard.Writable() {
		return ctrl.Result{RequeueAfter: pausedRetry}, nil
	}
	virtual, host := &corev1.PersistentVolumeClaim{}, &corev1.PersistentVolumeClaim{}
	exists, err := live(ctx, r.Virtual.Live, req.Namespace, req.Name, virtual)
	if err != nil || !exists || !validIdentity(virtual) {
		return ctrl.Result{}, err // A host claim without a virtual one is held, see Guard.
	}
	found, err := live(ctx, r.Host.Live, r.Cluster.workload(), translate.HostName(req.Namespace, req.Name), host)
	if err != nil {
		return ctrl.Result{}, err
	}
	matches := found && r.Cluster.matches(host, virtual)

	if !virtual.DeletionTimestamp.IsZero() {
		if !matches {
			if err := budgetExists(ctx, r.Host, r.Cluster); err != nil {
				return ctrl.Result{}, err
			}
			return ctrl.Result{}, r.finalize(ctx, virtual, false)
		}
		return ctrl.Result{}, r.remove(ctx, virtual, host)
	}
	if found && !matches {
		r.event(ctx, virtual, reasonConflict, "the host keeps a volume of this name from an earlier state of the cluster; an administrator must release it")
		return ctrl.Result{RequeueAfter: budgetRetry}, nil
	}
	if !found {
		return r.create(ctx, virtual)
	}
	if err := r.finalize(ctx, virtual, true); err != nil {
		return ctrl.Result{}, err
	}
	if err := r.expand(ctx, virtual, host); err != nil {
		return ctrl.Result{RequeueAfter: budgetRetry}, r.refused(ctx, virtual, err)
	}
	return ctrl.Result{}, r.report(ctx, virtual, host)
}

func (r *ClaimReconciler) create(ctx context.Context, virtual *corev1.PersistentVolumeClaim) (ctrl.Result, error) {
	if err := budgetExists(ctx, r.Host, r.Cluster); err != nil {
		return ctrl.Result{}, err
	}
	if virtual.Spec.VolumeName == translate.VolumeName(virtual) {
		// It had a volume. An empty one in its place would look like a loss of all data to the program that uses it.
		if virtual.Status.Phase == corev1.ClaimLost {
			return ctrl.Result{}, nil
		}
		r.event(ctx, virtual, reasonVolumeLost, "the volume does not exist on the host any more; it is not replaced by an empty one")
		status := *virtual.Status.DeepCopy()
		status.Phase = corev1.ClaimLost
		return ctrl.Result{}, r.writeStatus(ctx, virtual, status)
	}
	host, problems := r.Cluster.hostClaim(virtual)
	if len(problems) > 0 {
		r.event(ctx, virtual, reasonRejected, problems.ToAggregate().Error())
		return ctrl.Result{}, nil
	}
	if err := r.finalize(ctx, virtual, true); err != nil {
		return ctrl.Result{}, err
	}
	if err := r.Host.Create(ctx, host); err != nil {
		return ctrl.Result{RequeueAfter: budgetRetry}, r.refused(ctx, virtual, err)
	}
	return ctrl.Result{}, nil
}

// hostClaim translates a claim and checks its class. Every refusal of a claim by the syncer comes from here.
func (c Cluster) hostClaim(virtual *corev1.PersistentVolumeClaim) (*corev1.PersistentVolumeClaim, field.ErrorList) {
	class := c.DefaultStorageClass
	if virtual.Spec.StorageClassName != nil {
		class = *virtual.Spec.StorageClassName
	}
	host, problems := translate.Claim(virtual, class, c.options())
	if !slices.Contains(c.StorageClasses, class) {
		problems = append(problems, field.Invalid(field.NewPath("spec", "storageClassName"), shorten(class, 253), "this StorageClass is not available in this cluster"))
	}
	return host, problems
}

// expand copies a larger request. A smaller one is not possible on any cluster.
func (r *ClaimReconciler) expand(ctx context.Context, virtual, host *corev1.PersistentVolumeClaim) error {
	want := virtual.Spec.Resources.Requests[corev1.ResourceStorage]
	if want.Cmp(host.Spec.Resources.Requests[corev1.ResourceStorage]) <= 0 {
		return nil
	}
	updated := host.DeepCopy()
	updated.Spec.Resources.Requests[corev1.ResourceStorage] = want
	if err := r.Host.Patch(ctx, updated, client.MergeFrom(host)); err != nil {
		return err
	}
	updated.DeepCopyInto(host)
	return nil
}

// report copies the binding and the status.
func (r *ClaimReconciler) report(ctx context.Context, virtual, host *corev1.PersistentVolumeClaim) error {
	if host.Status.Phase == corev1.ClaimBound && virtual.Spec.VolumeName == "" {
		updated := virtual.DeepCopy()
		updated.Spec.VolumeName = translate.VolumeName(virtual)
		if err := r.Virtual.Patch(ctx, updated, client.MergeFromWithOptions(virtual, client.MergeFromWithOptimisticLock{})); err != nil {
			return client.IgnoreNotFound(err)
		}
		virtual = updated
	}
	if virtual.Spec.VolumeName != "" && virtual.Spec.VolumeName != translate.VolumeName(virtual) {
		r.event(ctx, virtual, reasonRejected, "spec.volumeName: the claim was bound to a volume that this cluster does not have")
		return nil
	}
	return r.writeStatus(ctx, virtual, translate.ClaimStatus(host))
}

func (r *ClaimReconciler) writeStatus(ctx context.Context, virtual *corev1.PersistentVolumeClaim, status corev1.PersistentVolumeClaimStatus) error {
	if equality.Semantic.DeepEqual(virtual.Status, status) {
		return nil
	}
	updated := virtual.DeepCopy()
	updated.Status = status
	return client.IgnoreNotFound(r.Virtual.Status().Patch(ctx, updated, client.MergeFromWithOptions(virtual, client.MergeFromWithOptimisticLock{})))
}

// remove deletes the host claim after the last virtual Pod has stopped using it.
func (r *ClaimReconciler) remove(ctx context.Context, virtual, host *corev1.PersistentVolumeClaim) error {
	if !host.DeletionTimestamp.IsZero() || slices.Contains(virtual.Finalizers, finalizerInUse) {
		return nil
	}
	current := &corev1.PersistentVolumeClaim{}
	if err := r.Guard.mayDelete(ctx, host, virtual, current, func() bool {
		return !current.DeletionTimestamp.IsZero() && !slices.Contains(current.Finalizers, finalizerInUse)
	}); err != nil {
		return err
	}
	return client.IgnoreNotFound(r.Host.Delete(ctx, host, client.Preconditions{UID: &host.UID}))
}

func (r *ClaimReconciler) finalize(ctx context.Context, virtual *corev1.PersistentVolumeClaim, present bool) error {
	return setFinalizer(ctx, r.Virtual, virtual, &corev1.PersistentVolumeClaim{}, present)
}

func (r *ClaimReconciler) event(ctx context.Context, virtual *corev1.PersistentVolumeClaim, reason, note string) {
	markUnsynced(ctx)
	r.Events.Eventf(virtual, nil, corev1.EventTypeWarning, reason, "Sync", "%s", shorten(note, 1000))
}

// refused reports a refusal of the host and returns every other error.
func (r *ClaimReconciler) refused(ctx context.Context, virtual *corev1.PersistentVolumeClaim, err error) error {
	if isDelayed(err) {
		r.event(ctx, virtual, reasonDelayed, noteDelayed)
	}
	if !apierrors.IsForbidden(err) && !apierrors.IsInvalid(err) {
		return err
	}
	log.FromContext(ctx).Info("The host refused a volume", "error", shorten(err.Error(), 1000))
	reason, message := refusal(err)
	r.event(ctx, virtual, reason, message)
	return nil
}

// claimConflict says why a Pod must not start yet. After a restore of an old database the previous Pod may still run
// and write to the same volume, although the virtual cluster does not know it.
func (r *PodReconciler) claimConflict(ctx context.Context, pod *corev1.Pod) (string, error) {
	claims := claimNames(pod)
	if len(claims) == 0 {
		return "", nil
	}
	for name := range claims {
		host := &corev1.PersistentVolumeClaim{}
		if found, err := live(ctx, r.Host.Live, pod.Namespace, name, host); err != nil {
			return "", err
		} else if !found {
			continue
		}
		if held, err := isHeld(ctx, r.Virtual, host, &corev1.PersistentVolumeClaim{}); err != nil {
			return "", err
		} else if held {
			return "a volume of the Pod belongs to an earlier state of the cluster; an administrator must release it", nil
		}
	}
	pods := &corev1.PodList{}
	if err := r.Host.List(ctx, pods, client.InNamespace(pod.Namespace)); err != nil {
		return "", err
	}
	for i := range pods.Items {
		other := &pods.Items[i]
		if terminal(other) {
			continue
		}
		for name := range claimNames(other) {
			if !claims[name] {
				continue
			}
			if held, err := isHeld(ctx, r.Virtual, other, &corev1.Pod{}); err != nil {
				return "", err
			} else if held {
				return "a Pod from an earlier state of the cluster still uses a volume of this Pod; an administrator must release it", nil
			}
		}
	}
	return "", nil
}

func claimNames(pod *corev1.Pod) map[string]bool {
	out := map[string]bool{}
	for _, v := range pod.Spec.Volumes {
		if v.PersistentVolumeClaim != nil {
			out[v.PersistentVolumeClaim.ClaimName] = true
		}
	}
	return out
}

// isHeld reports whether the virtual object of a host object does not exist, by a live read into virtual.
func isHeld(ctx context.Context, side Side, host, virtual client.Object) (bool, error) {
	annotations := host.GetAnnotations()
	found, err := live(ctx, side.Live, annotations[translate.AnnotationNamespace], annotations[translate.AnnotationName], virtual)
	return err == nil && (!found || string(virtual.GetUID()) != annotations[translate.AnnotationUID]), err
}

// ClassReconciler shows the allowed host StorageClasses in the virtual cluster, without their parameters.
type ClassReconciler struct {
	Cluster       Cluster
	Host, Virtual Side
	Guard         *Guard
}

// Reconcile implements reconcile.Reconciler.
func (r *ClassReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	if !r.Guard.Writable() {
		return ctrl.Result{RequeueAfter: pausedRetry}, nil
	}
	host, virtual := &storagev1.StorageClass{}, &storagev1.StorageClass{}
	hostErr := r.Host.Get(ctx, req.NamespacedName, host)
	virtualErr := r.Virtual.Get(ctx, req.NamespacedName, virtual)
	if client.IgnoreNotFound(hostErr) != nil || client.IgnoreNotFound(virtualErr) != nil {
		return ctrl.Result{}, fmt.Errorf("read StorageClass: %v, %v", hostErr, virtualErr)
	}
	remove := func() error {
		return client.IgnoreNotFound(r.Virtual.Delete(ctx, virtual, client.Preconditions{UID: &virtual.UID}))
	}
	if hostErr != nil || !slices.Contains(r.Cluster.StorageClasses, req.Name) {
		if virtualErr == nil && virtual.Provisioner == Provisioner {
			return ctrl.Result{}, remove()
		}
		return ctrl.Result{}, nil
	}

	desired := &storagev1.StorageClass{
		ObjectMeta: metav1.ObjectMeta{
			Name: host.Name, Labels: map[string]string{names.LabelComponent: names.ComponentSyncer},
			Annotations: map[string]string{annotationDefaultClass: fmt.Sprint(host.Name == r.Cluster.DefaultStorageClass)},
		},
		Provisioner: Provisioner, VolumeBindingMode: host.VolumeBindingMode, ReclaimPolicy: host.ReclaimPolicy,
		AllowVolumeExpansion: host.AllowVolumeExpansion,
	}
	if virtualErr != nil {
		return ctrl.Result{}, client.IgnoreAlreadyExists(r.Virtual.Create(ctx, desired))
	}
	if !equality.Semantic.DeepEqual(immutable(virtual), immutable(desired)) {
		// The event of the deletion brings it back.
		return ctrl.Result{}, remove()
	}
	updated := virtual.DeepCopy()
	updated.AllowVolumeExpansion = desired.AllowVolumeExpansion
	if updated.Annotations == nil {
		updated.Annotations = map[string]string{}
	}
	updated.Annotations[annotationDefaultClass] = desired.Annotations[annotationDefaultClass]
	if equality.Semantic.DeepEqual(virtual, updated) {
		return ctrl.Result{}, nil
	}
	return ctrl.Result{}, client.IgnoreNotFound(r.Virtual.Patch(ctx, updated, client.MergeFrom(virtual)))
}

// immutable returns the fields that the API server does not let anybody change.
func immutable(c *storagev1.StorageClass) storagev1.StorageClass {
	return storagev1.StorageClass{Provisioner: c.Provisioner, Parameters: c.Parameters, ReclaimPolicy: c.ReclaimPolicy, VolumeBindingMode: c.VolumeBindingMode}
}
