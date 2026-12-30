// Copyright The FastCluster Authors.
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"slices"
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/frans-hub-io/fastcluster/api/v1alpha1"
	"github.com/frans-hub-io/fastcluster/internal/names"
)

func TestEgressIsApplied(t *testing.T) {
	h := newHarness(t)
	h.Settings.HostCIDRs = []string{"10.1.0.0/16"}
	vc := cluster("egress")
	vc.Spec.Egress = v1alpha1.Egress{Internet: new(false), Allow: []v1alpha1.EgressRange{
		{CIDR: "10.1.2.0/24"},
		{CIDR: "198.51.100.0/24", Ports: []v1alpha1.EgressPort{{Protocol: corev1.ProtocolTCP, Port: 5432}}},
	}}
	h.create(vc)
	// check compares the three places that carry the allowance.
	check := func(cidrs ...string) {
		t.Helper()
		workload := names.WorkloadNamespace("egress")
		policy, namespace, syncer := &networkingv1.NetworkPolicy{}, &corev1.Namespace{}, &appsv1.Deployment{}
		h.get(policy, workload, "workload-egress")
		h.get(namespace, "", workload)
		h.get(syncer, names.SystemNamespace("egress"), names.ComponentSyncer)
		var open, listed []string
		for _, rule := range policy.Spec.Egress {
			if rule.To[0].IPBlock != nil {
				open = append(open, rule.To[0].IPBlock.CIDR)
			}
		}
		for _, entry := range strings.Fields(namespace.Annotations[names.AnnotationEgress]) {
			listed = append(listed, strings.Split(entry, ";")[0])
		}
		if !slices.Equal(open, cidrs) || !slices.Equal(listed, cidrs) {
			t.Errorf("policy %q, annotation %q, want %q", open, listed, cidrs)
		}
		command := strings.Join(syncer.Spec.Template.Spec.Containers[0].Command, " ")
		if got := strings.Count(command, `"cidr":`); got != len(cidrs) || strings.Contains(command, "10.1.2.0/24") {
			t.Errorf("the syncer gets %q", command)
		}
	}
	live := h.ready("egress")
	check("198.51.100.0/24")
	applied := meta.FindStatusCondition(live.Status.Conditions, v1alpha1.ConditionEgressApplied)
	if applied == nil || applied.Status != metav1.ConditionFalse || !strings.Contains(applied.Message, "10.1.2.0/24") || strings.Contains(applied.Message, "198.51.100.0/24") {
		t.Errorf("condition %+v", applied)
	}
	h.writes.Store(0)
	h.mustReconcile("egress")
	if n := h.writes.Load(); n != 0 {
		t.Errorf("%d writes on a settled cluster", n)
	}

	live.Spec.Egress = v1alpha1.Egress{Internet: new(true)}
	if err := api.Update(t.Context(), live); err != nil {
		t.Fatal(err)
	}
	live = h.mustReconcile("egress")
	check("0.0.0.0/0", "::/0")
	if !meta.IsStatusConditionTrue(live.Status.Conditions, v1alpha1.ConditionEgressApplied) {
		t.Errorf("conditions %+v", live.Status.Conditions)
	}
}
