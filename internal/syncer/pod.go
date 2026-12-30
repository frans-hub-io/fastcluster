// Copyright The FastCluster Authors.
// SPDX-License-Identifier: Apache-2.0

package syncer

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/validation/field"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	"github.com/frans-hub-io/fastcluster/internal/controlplane"
	"github.com/frans-hub-io/fastcluster/internal/translate"
)

const (
	pausedRetry = 5 * time.Second
	budgetRetry = 30 * time.Second
	unusedRetry = time.Minute

	reasonRejected = "FastClusterRejected"
	reasonBudget   = "BudgetExceeded"
	reasonHostLost = "HostPodLost"
	reasonConflict = "HostNameConflict"
	reasonIgnored  = "FieldIgnored"
	reasonHostNode = "HostNodeUnreachable"
	reasonDebug    = "EphemeralContainerRejected"
)

// PodReconciler moves one Pod, in both directions, each time either side changes.
type PodReconciler struct {
	Cluster       Cluster
	Host, Virtual Side
	Guard         *Guard
	Events        events.EventRecorder
	Now           func() time.Time

	copies  copies
	notices notices
	renew   sync.Map // virtual Pod UID to tokenTimes
	// copying is held for reading while a Pod is created, so that its copies are not taken for unused ones.
	copying sync.RWMutex
}

// Reconcile implements reconcile.Reconciler. The cases are the table in docs/design.md, section 5.
func (r *PodReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	if !r.Guard.Writable() {
		if r.Guard.Paused() != "" {
			return ctrl.Result{RequeueAfter: bumpPeriod}, r.followWhilePaused(ctx, req)
		}
		return ctrl.Result{RequeueAfter: pausedRetry}, nil
	}
	virtual := &corev1.Pod{}
	if err := r.Virtual.Get(ctx, req.NamespacedName, virtual); apierrors.IsNotFound(err) {
		found, err := live(ctx, r.Virtual.Live, req.Namespace, req.Name, virtual)
		if err != nil {
			return ctrl.Result{}, err
		}
		if !found {
			return ctrl.Result{}, nil // A host Pod without a virtual one is held, see Guard.
		}
	} else if err != nil {
		return ctrl.Result{}, err
	}
	if !validIdentity(virtual) {
		log.FromContext(ctx).Info("Skipping a Pod with an invalid identity", "identity", fmt.Sprintf("%.100q %.300q %.60q", virtual.Namespace, virtual.Name, virtual.UID))
		return ctrl.Result{}, nil
	}

	host, err := r.hostPod(ctx, virtual)
	if err != nil {
		return ctrl.Result{}, err
	}
	switch {
	case !virtual.DeletionTimestamp.IsZero():
		return r.delete(ctx, virtual, host)
	case host == nil:
		return r.create(ctx, virtual)
	case !r.Cluster.matches(host, virtual):
		r.event(virtual, corev1.EventTypeWarning, reasonConflict, "the host still has a Pod with the same name")
		return ctrl.Result{RequeueAfter: budgetRetry}, nil
	default:
		return r.follow(ctx, virtual, host)
	}
}

// hostPod returns nil only after a live read has shown that the Pod does not exist.
func (r *PodReconciler) hostPod(ctx context.Context, virtual *corev1.Pod) (*corev1.Pod, error) {
	host := &corev1.Pod{}
	name := translate.HostName(virtual.Namespace, virtual.Name)
	err := r.Host.Get(ctx, client.ObjectKey{Namespace: r.Cluster.workload(), Name: name}, host)
	if err == nil && r.Cluster.matches(host, virtual) {
		return host, nil
	}
	if client.IgnoreNotFound(err) != nil {
		return nil, err
	}
	host = &corev1.Pod{}
	if found, err := live(ctx, r.Host.Live, r.Cluster.workload(), name, host); err != nil || !found {
		return nil, err
	}
	return host, nil
}

// budgetExists proves that the host namespace is the prepared one, and not a new or half restored one.
func budgetExists(ctx context.Context, host Side, c Cluster) error {
	quota := &corev1.ResourceQuota{}
	found, err := live(ctx, host.Live, c.workload(), controlplane.BudgetName, quota)
	if err != nil {
		return err
	}
	if !found || !c.owns(quota) {
		return fmt.Errorf("the host namespace %s has no budget of this cluster", c.workload())
	}
	return nil
}

func terminal(p *corev1.Pod) bool {
	return p.Status.Phase == corev1.PodSucceeded || p.Status.Phase == corev1.PodFailed
}

func (r *PodReconciler) create(ctx context.Context, virtual *corev1.Pod) (ctrl.Result, error) {
	if terminal(virtual) {
		return ctrl.Result{}, nil
	}
	if err := budgetExists(ctx, r.Host, r.Cluster); err != nil {
		return ctrl.Result{}, err
	}
	if virtual.Spec.NodeName != "" {
		return ctrl.Result{}, r.lost(ctx, virtual)
	}
	if len(virtual.Spec.SchedulingGates) > 0 {
		return ctrl.Result{}, nil
	}
	namespace := &corev1.Namespace{}
	if err := r.Virtual.Get(ctx, client.ObjectKey{Name: virtual.Namespace}, namespace); err != nil || !namespace.DeletionTimestamp.IsZero() {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}

	r.copying.RLock()
	defer r.copying.RUnlock()
	links, err := r.serviceLinks(ctx, virtual.Namespace)
	if err != nil {
		return r.hostRefusal(ctx, virtual, err)
	}
	options := r.Cluster.options()
	options.ServiceLinks = links
	pod, problems := translate.TranslatePod(virtual, options)
	if len(problems) > 0 {
		return ctrl.Result{}, r.refuse(ctx, virtual, reasonRejected, problems.ToAggregate().Error(), problems...)
	}
	if err := r.isolate(ctx, virtual, pod.Host); err != nil {
		return ctrl.Result{}, err
	}
	pod.Host.Annotations[translate.AnnotationGeneration] = strconv.FormatInt(virtual.Generation, 10)
	if len(pod.Ignored) > 0 {
		pod.Host.Annotations[AnnotationIgnored] = shorten(strings.Join(pod.Ignored, ", "), 1000)
	}
	if conflict, err := r.claimConflict(ctx, pod.Host); err != nil {
		return ctrl.Result{}, err
	} else if conflict != "" {
		return ctrl.Result{RequeueAfter: budgetRetry}, r.refuse(ctx, virtual, reasonVolumeInUse, conflict)
	}
	if err := r.addFinalizer(ctx, virtual); err != nil {
		return ctrl.Result{}, err
	}
	next, err := r.writeTokens(ctx, virtual, pod, nil)
	if err != nil {
		return r.hostRefusal(ctx, virtual, err)
	}
	if err := r.syncCopies(ctx, virtual.Namespace, pod); err != nil {
		return r.hostRefusal(ctx, virtual, err)
	}
	if err := r.Host.Create(ctx, pod.Host); apierrors.IsAlreadyExists(err) {
		return ctrl.Result{RequeueAfter: time.Second}, nil
	} else if err != nil {
		return r.hostRefusal(ctx, virtual, err)
	}
	if len(pod.Ignored) > 0 {
		r.event(virtual, corev1.EventTypeNormal, reasonIgnored, "these fields have no effect in this cluster: "+pod.Host.Annotations[AnnotationIgnored])
	}
	if err := r.ownTokens(ctx, pod, pod.Host); err != nil {
		r.renew.Delete(virtual.UID)
		return ctrl.Result{}, err
	}
	return ctrl.Result{RequeueAfter: next}, nil
}

// follow keeps a running pair together: Binding, tokens, copies and status.
func (r *PodReconciler) follow(ctx context.Context, virtual, host *corev1.Pod) (ctrl.Result, error) {
	if err := r.addFinalizer(ctx, virtual); err != nil {
		return ctrl.Result{}, err
	}
	if virtual.Spec.NodeName == "" && host.Spec.NodeName != "" {
		binding := &corev1.Binding{
			ObjectMeta: metav1.ObjectMeta{Namespace: virtual.Namespace, Name: virtual.Name, UID: virtual.UID},
			Target:     corev1.ObjectReference{Kind: "Node", Name: host.Spec.NodeName},
		}
		err := r.Virtual.SubResource("binding").Create(ctx, virtual, binding)
		if apierrors.HasStatusCause(err, corev1.NamespaceTerminatingCause) || apierrors.IsNotFound(err) {
			return ctrl.Result{}, nil
		}
		if err != nil {
			return ctrl.Result{}, err
		}
		// The status goes after the Binding, when the cache shows it.
		return ctrl.Result{}, nil
	}
	if virtual.Spec.NodeName != host.Spec.NodeName && virtual.Spec.NodeName != "" && host.Spec.NodeName != "" {
		r.event(virtual, corev1.EventTypeWarning, reasonConflict, "the Pod was bound to another node than the one it runs on")
		return ctrl.Result{}, nil
	}
	if err := r.writeStatus(ctx, virtual, host); err != nil {
		return ctrl.Result{}, err
	}
	if terminal(host) {
		r.renew.Delete(virtual.UID)
		return ctrl.Result{}, nil
	}
	if !host.DeletionTimestamp.IsZero() {
		// Somebody drained the node or deleted the host Pod. The controller of the virtual Pod starts the next one.
		grace := max(1, int64(time.Until(host.DeletionTimestamp.Time).Seconds()))
		return ctrl.Result{}, r.deleteVirtual(ctx, virtual, grace)
	}

	options := r.Cluster.options()
	options.ServiceLinks = translate.ServiceLinksName(virtual.Namespace)
	pod, refused, problems := translate.TranslateRunning(virtual, options)
	if len(problems) > 0 {
		return ctrl.Result{}, nil // It ran with an earlier version of the rules and keeps running.
	}
	if err := r.syncCopies(ctx, virtual.Namespace, pod); err != nil {
		return ctrl.Result{}, err
	}
	next, err := r.writeTokens(ctx, virtual, pod, host)
	if err != nil {
		return ctrl.Result{}, err
	}
	if len(refused) > 0 {
		if note := strings.Join(refused, "; "); r.notices.first(string(virtual.UID), note, r.Now()) {
			r.event(virtual, corev1.EventTypeWarning, reasonDebug, note)
		}
	}
	if err := r.update(ctx, virtual, host, pod); apierrors.IsForbidden(err) || apierrors.IsInvalid(err) {
		reason, message := refusal(err)
		log.FromContext(ctx).Info("The host refused a change of a Pod", "error", shorten(err.Error(), 1000))
		r.event(virtual, corev1.EventTypeWarning, reason, message)
		return ctrl.Result{RequeueAfter: budgetRetry}, nil
	} else if err != nil {
		return ctrl.Result{}, err
	}
	return ctrl.Result{RequeueAfter: next}, nil
}

// isolate marks a host Pod that virtual NetworkPolicies select.
func (r *PodReconciler) isolate(ctx context.Context, virtual, host *corev1.Pod) error {
	policies := &networkingv1.NetworkPolicyList{}
	if err := r.Virtual.List(ctx, policies, client.InNamespace(virtual.Namespace)); err != nil {
		return err
	}
	ingress, egress := translate.Isolation(virtual, policies.Items)
	if ingress {
		host.Labels[translate.LabelIsolatedIngress] = "true"
	}
	if egress {
		host.Labels[translate.LabelIsolatedEgress] = "true"
	}
	return nil
}

// update sends the changes of a running Pod to the host. New ephemeral containers go first: the generation annotation in
// the second request says that the host has everything.
func (r *PodReconciler) update(ctx context.Context, virtual, host *corev1.Pod, pod *translate.Pod) error {
	debug := host.DeepCopy()
	for _, c := range pod.Ephemeral {
		if !slices.ContainsFunc(host.Spec.EphemeralContainers, func(known corev1.EphemeralContainer) bool { return known.Name == c.Name }) {
			debug.Spec.EphemeralContainers = append(debug.Spec.EphemeralContainers, c)
		}
	}
	if len(debug.Spec.EphemeralContainers) > len(host.Spec.EphemeralContainers) {
		if err := r.Host.SubResource("ephemeralcontainers").Patch(ctx, debug, client.StrategicMergeFrom(host)); err != nil {
			return err
		}
		host = debug
	}
	pod.Host.Annotations[translate.AnnotationGeneration] = strconv.FormatInt(virtual.Generation, 10)
	if err := r.isolate(ctx, virtual, pod.Host); err != nil {
		return err
	}
	updated := translate.Follow(host, pod.Host)
	if equality.Semantic.DeepEqual(host, updated) {
		return nil
	}
	return r.Host.Patch(ctx, updated, client.StrategicMergeFrom(host))
}

func (r *PodReconciler) delete(ctx context.Context, virtual, host *corev1.Pod) (ctrl.Result, error) {
	r.renew.Delete(virtual.UID)
	r.notices.forget(string(virtual.UID))
	if host != nil && r.Cluster.matches(host, virtual) {
		if virtual.Spec.NodeName == host.Spec.NodeName {
			if err := r.writeStatus(ctx, virtual, host); err != nil {
				return ctrl.Result{}, err
			}
		}
		// Grace 0 would remove the object before the kubelet has stopped the containers, and a new Pod with the same
		// name could write to the same volume.
		grace := int64(1)
		if g := virtual.DeletionGracePeriodSeconds; g != nil {
			grace = max(1, *g)
		}
		if !host.DeletionTimestamp.IsZero() && host.DeletionGracePeriodSeconds != nil && *host.DeletionGracePeriodSeconds <= grace {
			if r.Now().Sub(host.DeletionTimestamp.Time) > time.Minute {
				r.event(virtual, corev1.EventTypeWarning, reasonHostNode, "the node does not confirm that the Pod has stopped; an administrator must check it")
				return ctrl.Result{RequeueAfter: 5 * time.Minute}, nil
			}
			return ctrl.Result{RequeueAfter: time.Until(host.DeletionTimestamp.Time) + 61*time.Second}, nil
		}
		current := &corev1.Pod{}
		if err := r.Guard.mayDelete(ctx, host, virtual, current, func() bool { return !current.DeletionTimestamp.IsZero() }); err != nil {
			return ctrl.Result{}, err
		}
		err := r.Host.Delete(ctx, host, client.GracePeriodSeconds(grace), client.Preconditions{UID: &host.UID})
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}

	if err := budgetExists(ctx, r.Host, r.Cluster); err != nil {
		return ctrl.Result{}, err
	}
	if virtual.DeletionGracePeriodSeconds == nil || *virtual.DeletionGracePeriodSeconds != 0 {
		if err := r.deleteVirtual(ctx, virtual, 0); err != nil {
			return ctrl.Result{}, err
		}
	}
	if !slices.Contains(virtual.Finalizers, Finalizer) {
		return ctrl.Result{}, nil
	}
	patch := map[string]any{"metadata": map[string]any{"uid": virtual.UID, "$deleteFromPrimitiveList/finalizers": []string{Finalizer}}}
	if !terminal(virtual) {
		patch["status"] = map[string]any{"phase": corev1.PodFailed}
	}
	return ctrl.Result{}, r.patchStatus(ctx, virtual, patch)
}

// lost handles a bound virtual Pod without a host Pod. It must never be created again: its volumes may be in use, and
// its containers may already have done their work.
func (r *PodReconciler) lost(ctx context.Context, virtual *corev1.Pod) error {
	const message = "the Pod does not exist on the host; Pods created with spec.nodeName are not supported"
	now := metav1.NewTime(r.Now())
	err := r.patchStatus(ctx, virtual, map[string]any{
		"metadata": map[string]any{"uid": virtual.UID},
		"status": map[string]any{
			"phase": corev1.PodFailed, "reason": reasonHostLost, "message": message,
			"conditions": []corev1.PodCondition{{
				Type: corev1.DisruptionTarget, Status: corev1.ConditionTrue, Reason: reasonHostLost, Message: message, LastTransitionTime: now,
			}},
		},
	})
	if err != nil || metav1.GetControllerOf(virtual) == nil {
		return err
	}
	return r.deleteVirtual(ctx, virtual, 0)
}

func (r *PodReconciler) deleteVirtual(ctx context.Context, virtual *corev1.Pod, grace int64) error {
	err := r.Virtual.Delete(ctx, virtual, client.GracePeriodSeconds(grace), client.Preconditions{UID: &virtual.UID})
	return client.IgnoreNotFound(err)
}

func (r *PodReconciler) addFinalizer(ctx context.Context, virtual *corev1.Pod) error {
	if slices.Contains(virtual.Finalizers, Finalizer) {
		return nil
	}
	return r.patchStatus(ctx, virtual, map[string]any{"metadata": map[string]any{"uid": virtual.UID, "finalizers": []string{Finalizer}}})
}

// patchStatus writes through the status subresource, which webhooks of the developer on Pods do not see.
func (r *PodReconciler) patchStatus(ctx context.Context, virtual *corev1.Pod, patch map[string]any) error {
	data, err := json.Marshal(patch)
	if err != nil {
		return err
	}
	target := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: virtual.Namespace, Name: virtual.Name}}
	return client.IgnoreNotFound(r.Virtual.Status().Patch(ctx, target, client.RawPatch(types.StrategicMergePatchType, data)))
}

func (r *PodReconciler) writeStatus(ctx context.Context, virtual, host *corev1.Pod) error {
	desired := translate.PodStatus(virtual, host)
	if ignored := host.Annotations[AnnotationIgnored]; ignored != "" {
		setCondition(&desired, corev1.PodCondition{
			Type: ConditionFieldsIgnored, Status: corev1.ConditionTrue, Reason: reasonIgnored, Message: ignored, LastTransitionTime: host.CreationTimestamp,
		})
	}
	return r.updateStatus(ctx, virtual, desired)
}

func (r *PodReconciler) updateStatus(ctx context.Context, virtual *corev1.Pod, desired corev1.PodStatus) error {
	if equality.Semantic.DeepEqual(virtual.Status, desired) {
		return nil
	}
	updated := virtual.DeepCopy()
	updated.Status = desired
	err := r.Virtual.Status().Patch(ctx, updated, client.MergeFromWithOptions(virtual, client.MergeFromWithOptimisticLock{}))
	return client.IgnoreNotFound(err)
}

func setCondition(status *corev1.PodStatus, condition corev1.PodCondition) {
	for i, c := range status.Conditions {
		if c.Type != condition.Type {
			continue
		}
		if c.Status == condition.Status {
			condition.LastTransitionTime = c.LastTransitionTime
		}
		status.Conditions[i] = condition
		return
	}
	status.Conditions = append(status.Conditions, condition)
}

// refuse reports why a Pod does not run. The reason is never Unschedulable: some operators delete the volumes of a Pod
// that has this reason.
func (r *PodReconciler) refuse(ctx context.Context, virtual *corev1.Pod, reason, message string, problems ...*field.Error) error {
	message = shorten(message, 1000)
	markUnsynced(ctx)
	countRefusal(reason, problems)
	status := *virtual.Status.DeepCopy()
	setCondition(&status, corev1.PodCondition{
		Type: corev1.PodScheduled, Status: corev1.ConditionFalse, Reason: reason, Message: message, LastTransitionTime: metav1.NewTime(r.Now()),
	})
	if equality.Semantic.DeepEqual(virtual.Status, status) {
		return nil
	}
	r.event(virtual, corev1.EventTypeWarning, reason, message)
	return r.updateStatus(ctx, virtual, status)
}

// hostRefusal shows the developer the refusals that are about the developer's own Pod and hides the others.
func (r *PodReconciler) hostRefusal(ctx context.Context, virtual *corev1.Pod, err error) (ctrl.Result, error) {
	if !apierrors.IsForbidden(err) && !apierrors.IsInvalid(err) {
		return ctrl.Result{}, err
	}
	reason, message := refusal(err)
	log.FromContext(ctx).Info("The host refused a Pod", "error", shorten(err.Error(), 1000))
	return ctrl.Result{RequeueAfter: budgetRetry}, r.refuse(ctx, virtual, reason, message)
}

// refusal says what the developer may know about a refusal of the host. The log has the rest.
func refusal(err error) (reason, message string) {
	text := err.Error()
	if i := strings.Index(text, "exceeded quota: "); i >= 0 {
		return reasonBudget, text[i:]
	}
	if i := strings.Index(text, "violates PodSecurity"); i >= 0 {
		return reasonRejected, text[i:]
	}
	return reasonRejected, "refused by a host policy"
}

func (r *PodReconciler) event(virtual *corev1.Pod, kind, reason, note string) {
	r.Events.Eventf(virtual, nil, kind, reason, "Sync", "%s", shorten(note, 1000))
}

func shorten(s string, limit int) string {
	if len(s) <= limit {
		return s
	}
	return strings.ToValidUTF8(s[:limit-3], "") + "..."
}
