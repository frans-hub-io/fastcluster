// Copyright The FastCluster Authors.
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"maps"
	"strings"
	"sync"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/frans-hub-io/fastcluster/api/v1alpha1"
	"github.com/frans-hub-io/fastcluster/internal/controlplane"
	"github.com/frans-hub-io/fastcluster/internal/names"
)

// Reasons of the condition ControlPlaneCurrent.
const (
	updateCurrent  = "Current"
	updateWaiting  = "Waiting"
	updateUpdating = "Updating"
	updateStalled  = "Stalled"
)

const (
	stallAfter = 10 * time.Minute
	// The first clusters in the queue ask for a place this often, the others less often. While updates are stopped, all of
	// them ask with resyncPeriod, like clusters that wait for nothing.
	queuePeriod = 15 * time.Second
	backPeriod  = time.Minute
	// A cluster that is this late to ask again does not hold up the ones behind it.
	queueSlack = time.Minute
	// The Event about stopped updates is repeated this often, because Events disappear after an hour.
	stoppedPeriod = 30 * time.Minute

	// notReadyBefore is the message of an update that began on a broken or stalled control plane. If it stalls, the update
	// is not the reason, so it frees its place.
	notReadyBefore = "the control plane was not ready before this update"
	updatesStopped = "updates are stopped, because as many clusters as may be updated at one time are stalled"
	ownChangeWaits = "; the change of this cluster waits too, because it would bring the new revision with it"
)

// updates is what this process knows about the updates of all clusters. It is newer than the conditions in the cache.
type updates struct {
	mu    sync.Mutex
	known map[types.UID]updateState
	// reported is the number of stalled clusters in the last Event about stopped updates.
	reported   int
	reportedAt time.Time
}

// updateState is the condition ControlPlaneCurrent, without a reason while a new control plane has not been ready yet. Its
// transition time follows the reason too, because an update has a time limit.
type updateState struct {
	metav1.Condition
	// queued is until when a waiting cluster holds up the ones behind it.
	queued time.Time
}

func (s updateState) holdsPlace(vc *v1alpha1.VirtualCluster) bool {
	return s.Reason == updateUpdating || s.Reason == updateStalled && s.Message != notReadyBefore && vc.Annotations[names.AnnotationReleasePlace] != "true"
}

func conditionState(vc *v1alpha1.VirtualCluster) updateState {
	if c := meta.FindStatusCondition(vc.Status.Conditions, v1alpha1.ConditionControlPlaneCurrent); c != nil {
		return updateState{Condition: *c}
	}
	return updateState{}
}

func newState(reason, message string, now time.Time) updateState {
	status := metav1.ConditionFalse
	if reason == updateCurrent {
		status = metav1.ConditionTrue
	}
	return updateState{Condition: metav1.Condition{
		Type: v1alpha1.ConditionControlPlaneCurrent, Status: status, Reason: reason, Message: message,
		LastTransitionTime: metav1.NewTime(now.Truncate(time.Second)),
	}}
}

// rollout writes the four workloads of a control plane, the API server first. Nothing else writes them. A change that does
// not come from the cluster itself waits for a place. It returns when to look again.
func (r *Reconciler) rollout(ctx context.Context, vc *v1alpha1.VirtualCluster, addresses controlplane.Addresses, workloads []client.Object) (time.Duration, error) {
	revision, err := templateHash(workloads)
	if err != nil {
		return 0, err
	}
	inputs, err := ownInputs(vc, addresses)
	if err != nil {
		return 0, err
	}
	api := workloads[0]
	api.SetAnnotations(merge(api.GetAnnotations(), map[string]string{names.AnnotationRevision: revision, names.AnnotationInputs: inputs}))
	live := &appsv1.StatefulSet{}
	err = r.Get(ctx, client.ObjectKeyFromObject(api), live)
	if client.IgnoreNotFound(err) != nil {
		return 0, err
	}
	missing := err != nil

	now, state := r.Now(), r.updateState(vc)
	switch {
	case missing:
		if !state.holdsPlace(vc) {
			state = updateState{}
		}
	case live.Annotations[names.AnnotationRevision] == revision:
	case state.Reason == "" && vc.Status.Phase != v1alpha1.PhaseReady:
		// It has never been ready, so there is nothing to protect.
	default:
		next := newState(updateUpdating, "", now)
		if state.Reason == updateUpdating {
			next.Message = state.Message
		} else if ready, err := r.rolledOut(ctx, workloads, false); err != nil {
			return 0, err
		} else if !ready || state.Reason == updateStalled {
			next.Message = notReadyBefore
		}
		granted, wait, err := r.takePlace(ctx, vc, next, state.holdsPlace(vc), ownChange(live.Annotations[names.AnnotationInputs], inputs))
		if err != nil {
			return 0, err
		}
		if !granted {
			setUpdateState(vc, r.updateState(vc))
			return wait, r.createMissing(ctx, workloads)
		}
		// The status goes first. An operator that starts again then still counts this cluster.
		if err := r.saveUpdateState(ctx, vc, next); err != nil {
			return 0, err
		}
		state = next
	}

	for _, obj := range workloads {
		if err := r.apply(ctx, obj); err != nil {
			return 0, err
		}
	}
	done, err := r.rolledOut(ctx, workloads, true)
	switch {
	case err != nil:
		return 0, err
	case state.Reason == updateWaiting, done && state.Reason != updateCurrent:
		state = newState(updateCurrent, "", now)
	case state.Reason == updateUpdating && now.Sub(state.LastTransitionTime.Time) >= stallAfter:
		state = newState(updateStalled, state.Message, now)
	}
	before := r.updateState(vc).Reason
	r.keepUpdateState(vc, state)
	setUpdateState(vc, state)
	if state.Reason == updateStalled || state.Reason != before {
		// Updates can stop while no cluster waits, and then nobody else reports it.
		if err := r.reportUpdates(ctx); err != nil {
			return 0, err
		}
	}
	if state.Reason == updateUpdating {
		return retryPeriod * 6, nil
	}
	return resyncPeriod, nil
}

// places counts the clusters of the host by what they do in an update.
type places struct {
	updating, stalled, waiting int
	// ahead are the waiting clusters before a given one.
	ahead int
}

// stopped reports whether no update can start until somebody acts.
func (p places) stopped(limit int) bool { return p.stalled >= limit }

// count looks at all clusters except vc. The lock of updates must be held.
func (r *Reconciler) count(all []v1alpha1.VirtualCluster, vc *v1alpha1.VirtualCluster) (p places) {
	now := r.Now()
	for i := range all {
		other := &all[i]
		if vc != nil && other.UID == vc.UID || !other.DeletionTimestamp.IsZero() {
			continue
		}
		state, seen := r.updates.known[other.UID]
		if !seen {
			state = conditionState(other)
		}
		switch {
		case state.Reason == updateWaiting:
			p.waiting++
			if vc != nil && now.Before(state.queued) && other.Name < vc.Name {
				p.ahead++
			}
		case !state.holdsPlace(other):
		case state.Reason == updateStalled:
			p.stalled++
		default:
			p.updating++
		}
	}
	return p
}

// takePlace starts the update of a cluster or puts it into the queue. A place is free while fewer clusters than the limit
// are in an update or stalled after one. The queue goes by name. A cluster never gets a place when it asks for the first
// time, because the ones before it may not have asked yet. One that holds a place keeps it. One with a change of its own
// (own) gets one in any case, unless updates are stopped and the change could bring a new revision with it.
func (r *Reconciler) takePlace(ctx context.Context, vc *v1alpha1.VirtualCluster, next updateState, holds, own bool) (bool, time.Duration, error) {
	u := &r.updates
	u.mu.Lock()
	defer u.mu.Unlock()
	all := &v1alpha1.VirtualClusterList{}
	if err := r.List(ctx, all); err != nil {
		return false, 0, err
	}
	exists := map[types.UID]bool{vc.UID: true}
	for i := range all.Items {
		exists[all.Items[i].UID] = all.Items[i].DeletionTimestamp.IsZero()
	}
	maps.DeleteFunc(u.known, func(uid types.UID, _ updateState) bool { return !exists[uid] })

	now, p := r.Now(), r.count(all.Items, vc)
	stopped := p.stopped(r.MaxConcurrentUpdates)
	// This process has seen a cluster that is current with its flags, so no revision of the operator is pending there.
	before := u.known[vc.UID]
	if holds || own && (!stopped || before.Reason == updateCurrent) || before.Reason == updateWaiting && p.updating+p.stalled+p.ahead < r.MaxConcurrentUpdates {
		u.set(vc.UID, next)
		return true, 0, nil
	}
	waiting := conditionState(vc)
	if waiting.Reason != updateWaiting {
		waiting = newState(updateWaiting, "", now)
	}
	if before.Reason == updateWaiting {
		waiting = before
	}
	wait := queuePeriod
	waiting.Message = ""
	switch {
	case stopped:
		wait, waiting.Message = resyncPeriod, updatesStopped
		if own {
			waiting.Message += ownChangeWaits
		}
	case p.ahead >= 2*r.MaxConcurrentUpdates:
		wait = backPeriod
	}
	waiting.queued = now.Add(wait + queueSlack)
	u.set(vc.UID, waiting)
	r.reportStopped(p, stopped, now)
	return false, wait, nil
}

func (r *Reconciler) reportUpdates(ctx context.Context) error {
	all := &v1alpha1.VirtualClusterList{}
	if err := r.List(ctx, all); err != nil {
		return err
	}
	r.updates.mu.Lock()
	defer r.updates.mu.Unlock()
	p := r.count(all.Items, nil)
	r.reportStopped(p, p.stopped(r.MaxConcurrentUpdates), r.Now())
	return nil
}

// reportStopped records an Event of the operator when updates stop, when another number of clusters is stalled, and from
// time to time while that lasts.
func (r *Reconciler) reportStopped(p places, stopped bool, now time.Time) {
	u := &r.updates
	if !stopped {
		u.reported = 0
		return
	}
	if p.stalled == u.reported && now.Sub(u.reportedAt) < stoppedPeriod {
		return
	}
	u.reported, u.reportedAt = p.stalled, now
	r.Events.Eventf(r.self(), nil, corev1.EventTypeWarning, "UpdatesStopped", "Update", "%d virtual clusters are stalled after an update, so no other one is updated; the limit is %d", p.stalled, r.MaxConcurrentUpdates)
}

// self is what Events about the whole installation belong to.
func (r *Reconciler) self() *corev1.ObjectReference {
	return &corev1.ObjectReference{APIVersion: "v1", Kind: rbacv1.ServiceAccountKind, Namespace: r.Settings.OperatorNamespace, Name: r.ServiceAccount}
}

func (u *updates) set(uid types.UID, state updateState) {
	if u.known == nil {
		u.known = map[types.UID]updateState{}
	}
	u.known[uid] = state
}

func (r *Reconciler) updateState(vc *v1alpha1.VirtualCluster) updateState {
	r.updates.mu.Lock()
	defer r.updates.mu.Unlock()
	if state, ok := r.updates.known[vc.UID]; ok {
		return state
	}
	return conditionState(vc)
}

func (r *Reconciler) keepUpdateState(vc *v1alpha1.VirtualCluster, state updateState) {
	r.updates.mu.Lock()
	defer r.updates.mu.Unlock()
	r.updates.set(vc.UID, state)
}

func setUpdateState(vc *v1alpha1.VirtualCluster, state updateState) {
	if state.Reason == "" {
		meta.RemoveStatusCondition(&vc.Status.Conditions, v1alpha1.ConditionControlPlaneCurrent)
		return
	}
	state.ObservedGeneration = vc.Generation
	if c := meta.FindStatusCondition(vc.Status.Conditions, v1alpha1.ConditionControlPlaneCurrent); c != nil {
		*c = state.Condition
		return
	}
	vc.Status.Conditions = append(vc.Status.Conditions, state.Condition)
}

// saveUpdateState writes the condition now instead of at the end of the reconcile.
func (r *Reconciler) saveUpdateState(ctx context.Context, vc *v1alpha1.VirtualCluster, state updateState) error {
	before := vc.DeepCopy()
	setUpdateState(vc, state)
	// The answer replaces the object, so it must not be the one that still collects the rest of the status.
	return r.writeStatus(ctx, before, vc.DeepCopy())
}

// createMissing repairs a waiting cluster without a change of the workloads that it has.
func (r *Reconciler) createMissing(ctx context.Context, workloads []client.Object) error {
	for _, obj := range workloads {
		err := r.Get(ctx, client.ObjectKeyFromObject(obj), obj.DeepCopyObject().(client.Object))
		if apierrors.IsNotFound(err) {
			err = r.apply(ctx, obj)
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// rolledOut reports whether every replica of the workloads is ready and none of an older template is left. With current
// they must also be the ones that apply has written, and have been ready for a while. A cache that is behind then answers
// no.
func (r *Reconciler) rolledOut(ctx context.Context, workloads []client.Object, current bool) (bool, error) {
	for _, desired := range workloads {
		var live client.Object
		var ready func() bool
		switch desired.(type) {
		case *appsv1.StatefulSet:
			s := &appsv1.StatefulSet{}
			live, ready = s, func() bool {
				return s.Status.ObservedGeneration >= s.Generation && s.Status.UpdatedReplicas >= *s.Spec.Replicas && s.Status.ReadyReplicas >= *s.Spec.Replicas &&
					(!current || s.Status.AvailableReplicas >= *s.Spec.Replicas)
			}
		case *appsv1.Deployment:
			d := &appsv1.Deployment{}
			live, ready = d, func() bool {
				return d.Status.ObservedGeneration >= d.Generation && d.Status.UpdatedReplicas >= *d.Spec.Replicas &&
					d.Status.Replicas == d.Status.UpdatedReplicas && d.Status.ReadyReplicas >= *d.Spec.Replicas &&
					(!current || d.Status.AvailableReplicas >= *d.Spec.Replicas)
			}
		default:
			return false, fmt.Errorf("rollout: unsupported type %T", desired)
		}
		if err := r.Get(ctx, client.ObjectKeyFromObject(desired), live); err != nil {
			return false, client.IgnoreNotFound(err)
		}
		if current && live.GetAnnotations()[names.AnnotationSpecHash] != desired.GetAnnotations()[names.AnnotationSpecHash] || !ready() {
			return false, nil
		}
	}
	return true, nil
}

func templateHash(workloads []client.Object) (string, error) {
	var templates []corev1.PodTemplateSpec
	for _, obj := range workloads {
		switch w := obj.(type) {
		case *appsv1.StatefulSet:
			templates = append(templates, w.Spec.Template)
		case *appsv1.Deployment:
			templates = append(templates, w.Spec.Template)
		default:
			return "", fmt.Errorf("rollout: unsupported type %T", obj)
		}
	}
	return hashJSON(templates)
}

// ownInputs describes what the templates take from the cluster itself, as <generation>/<hash of the spec>/<hash of the
// addresses>. Everything else comes from the operator.
func ownInputs(vc *v1alpha1.VirtualCluster, addresses controlplane.Addresses) (string, error) {
	spec, err := hashJSON(templateFields(vc.Spec))
	if err != nil {
		return "", err
	}
	address, err := hashJSON(addresses)
	return fmt.Sprintf("%d/%s/%s", vc.Generation, spec, address), err
}

// templateFields keeps the fields that reach the workloads. A change of the owner or of the allowance for egress, for
// example, must not start an update.
func templateFields(s v1alpha1.VirtualClusterSpec) v1alpha1.VirtualClusterSpec {
	return v1alpha1.VirtualClusterSpec{
		KubernetesVersion: s.KubernetesVersion, StorageClasses: s.StorageClasses, NodeSelector: s.NodeSelector, ControlPlane: s.ControlPlane,
		Access: s.Access, DNS: s.DNS, Routing: s.Routing,
	}
}

// ownChange compares two results of ownInputs. A new release can add a field with a default, which changes the hash of
// every spec but no generation, so both must differ.
func ownChange(before, after string) bool {
	old, now := strings.Split(before, "/"), strings.Split(after, "/")
	return len(old) == 3 && (old[0] != now[0] && old[1] != now[1] || old[2] != now[2])
}

func hashJSON(value any) (string, error) {
	data, err := json.Marshal(value)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:16]), nil
}
