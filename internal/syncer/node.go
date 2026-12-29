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
	if err := r.Host.Get(ctx, req.NamespacedName, host); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	virtual := &corev1.Node{}
	err := r.Virtual.Get(ctx, req.NamespacedName, virtual)
	missing := apierrors.IsNotFound(err)
	switch {
	case client.IgnoreNotFound(err) != nil:
		return ctrl.Result{}, err
	case missing && !usable(host):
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
	if equality.Semantic.DeepEqual(virtual.Status, updated.Status) {
		return ctrl.Result{}, nil
	}
	return ctrl.Result{}, client.IgnoreNotFound(r.Virtual.Status().Patch(ctx, updated, client.MergeFrom(virtual)))
}

// usable reports whether Pods without tolerations may run on the node. Taints of node conditions come and go.
func usable(host *corev1.Node) bool {
	return !slices.ContainsFunc(host.Spec.Taints, func(t corev1.Taint) bool {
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
