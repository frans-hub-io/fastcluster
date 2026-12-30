// Copyright The FastCluster Authors.
// SPDX-License-Identifier: Apache-2.0

package syncer

import (
	"context"
	"maps"
	"slices"
	"strings"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/frans-hub-io/fastcluster/internal/controlplane"
	"github.com/frans-hub-io/fastcluster/internal/translate"
)

// NodeReconciler shows the host nodes on which Pods of this cluster can run.
type NodeReconciler struct {
	Cluster       Cluster
	Host, Virtual Side
	Guard         *Guard
}

// Reconcile implements reconcile.Reconciler.
func (r *NodeReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	if !r.Guard.Writable() {
		return ctrl.Result{RequeueAfter: pausedRetry}, nil
	}
	host := &corev1.Node{}
	hostErr := r.Host.Get(ctx, req.NamespacedName, host)
	if client.IgnoreNotFound(hostErr) != nil {
		return ctrl.Result{}, hostErr
	}
	virtual := &corev1.Node{}
	err := r.Virtual.Get(ctx, req.NamespacedName, virtual)
	missing := apierrors.IsNotFound(err)
	if err == nil && (hostErr != nil || !r.usable(host)) {
		// Logs and exec of the Pods that still run there need the Node.
		used, err := r.used(ctx, req.Name)
		if err != nil {
			return ctrl.Result{}, err
		}
		if !used {
			return ctrl.Result{}, client.IgnoreNotFound(r.Virtual.Delete(ctx, virtual, client.Preconditions{UID: &virtual.UID}))
		}
	}
	if hostErr != nil {
		if missing {
			return ctrl.Result{}, nil
		}
		return ctrl.Result{RequeueAfter: unusedRetry}, client.IgnoreNotFound(r.unknown(ctx, virtual))
	}
	result := ctrl.Result{}
	if !r.usable(host) {
		result.RequeueAfter = unusedRetry
	}
	switch {
	case client.IgnoreNotFound(err) != nil:
		return ctrl.Result{}, err
	case missing && !r.usable(host):
		return ctrl.Result{}, nil
	case missing:
		virtual = &corev1.Node{
			ObjectMeta: metav1.ObjectMeta{Name: host.Name, Labels: nodeLabels(host)},
			Spec:       corev1.NodeSpec{Unschedulable: host.Spec.Unschedulable},
		}
		if err := r.Virtual.Create(ctx, virtual); err != nil {
			return ctrl.Result{}, client.IgnoreAlreadyExists(err)
		}
	default:
		desired := virtual.DeepCopy()
		if desired.Labels == nil {
			desired.Labels = map[string]string{}
		}
		maps.Copy(desired.Labels, nodeLabels(host))
		desired.Spec.Unschedulable = host.Spec.Unschedulable
		desired.Spec.Taints = nil
		if !equality.Semantic.DeepEqual(virtual, desired) {
			if err := r.Virtual.Patch(ctx, desired, client.MergeFrom(virtual)); err != nil {
				return ctrl.Result{}, client.IgnoreNotFound(err)
			}
			virtual = desired
		}
	}

	quota := &corev1.ResourceQuota{}
	if err := r.Host.Live.Get(ctx, client.ObjectKey{Namespace: r.Cluster.workload(), Name: controlplane.BudgetName}, quota); err != nil {
		return ctrl.Result{}, err
	}
	updated := virtual.DeepCopy()
	updated.Status = nodeStatus(host, quota)
	updated.Status.Addresses = []corev1.NodeAddress{{Type: corev1.NodeInternalIP, Address: r.Cluster.NodeAddress}}
	updated.Status.DaemonEndpoints.KubeletEndpoint.Port = controlplane.StreamingPort
	if equality.Semantic.DeepEqual(virtual.Status, updated.Status) {
		return result, nil
	}
	return result, client.IgnoreNotFound(r.Virtual.Status().Patch(ctx, updated, client.MergeFrom(virtual)))
}

// used reports whether a Pod of this cluster is still on the node, on either side.
func (r *NodeReconciler) used(ctx context.Context, node string) (bool, error) {
	pods := &corev1.PodList{}
	if err := r.Host.List(ctx, pods, client.InNamespace(r.Cluster.workload())); err != nil {
		return false, err
	}
	if slices.ContainsFunc(pods.Items, func(p corev1.Pod) bool { return p.Spec.NodeName == node }) {
		return true, nil
	}
	if err := r.Virtual.List(ctx, pods); err != nil {
		return false, err
	}
	return slices.ContainsFunc(pods.Items, func(p corev1.Pod) bool { return p.Spec.NodeName == node && !terminal(&p) }), nil
}

// unknown shows that nobody reports about the node any more.
func (r *NodeReconciler) unknown(ctx context.Context, virtual *corev1.Node) error {
	updated := virtual.DeepCopy()
	for i, c := range updated.Status.Conditions {
		if c.Type == corev1.NodeReady && c.Status != corev1.ConditionUnknown {
			updated.Status.Conditions[i].Status, updated.Status.Conditions[i].Reason = corev1.ConditionUnknown, "HostNodeGone"
			updated.Status.Conditions[i].LastTransitionTime = metav1.Now()
			return r.Virtual.Status().Patch(ctx, updated, client.MergeFrom(virtual))
		}
	}
	return nil
}

// usable reports whether Pods without tolerations may run on the node. Taints of node conditions come and go.
func (r *NodeReconciler) usable(host *corev1.Node) bool {
	return labels.SelectorFromSet(r.Cluster.NodeSelector).Matches(labels.Set(host.Labels)) && !slices.ContainsFunc(host.Spec.Taints, func(t corev1.Taint) bool {
		return t.Effect != corev1.TaintEffectPreferNoSchedule && !strings.HasPrefix(t.Key, "node.kubernetes.io/")
	})
}

func nodeLabels(host *corev1.Node) map[string]string {
	out := map[string]string{}
	for _, key := range translate.NodeLabels {
		if value, ok := host.Labels[key]; ok {
			out[key] = value
		}
	}
	return out
}

func nodeStatus(host *corev1.Node, quota *corev1.ResourceQuota) corev1.NodeStatus {
	allocatable := corev1.ResourceList{}
	for name, hard := range map[corev1.ResourceName]corev1.ResourceName{
		corev1.ResourceCPU: corev1.ResourceLimitsCPU, corev1.ResourceMemory: corev1.ResourceLimitsMemory,
		corev1.ResourceEphemeralStorage: corev1.ResourceLimitsEphemeralStorage, corev1.ResourcePods: corev1.ResourcePods,
	} {
		value, ok := host.Status.Allocatable[name]
		if !ok {
			continue
		}
		if budget, ok := quota.Spec.Hard[hard]; ok && budget.Cmp(value) < 0 {
			value = budget
		}
		allocatable[name] = value.DeepCopy()
	}
	var conditions []corev1.NodeCondition
	for _, c := range host.Status.Conditions {
		switch c.Type {
		case corev1.NodeReady, corev1.NodeMemoryPressure, corev1.NodeDiskPressure, corev1.NodePIDPressure:
			// The heartbeat would cause a write every few minutes, and the message may describe the host.
			conditions = append(conditions, corev1.NodeCondition{Type: c.Type, Status: c.Status, Reason: c.Reason, LastTransitionTime: c.LastTransitionTime})
		}
	}
	info := host.Status.NodeInfo
	return corev1.NodeStatus{
		Capacity: allocatable, Allocatable: allocatable, Conditions: conditions,
		NodeInfo: corev1.NodeSystemInfo{
			Architecture: info.Architecture, OperatingSystem: info.OperatingSystem, KubeletVersion: info.KubeletVersion,
			ContainerRuntimeVersion: info.ContainerRuntimeVersion,
		},
	}
}
