// Copyright The FastCluster Authors.
// SPDX-License-Identifier: Apache-2.0

package translate

import (
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func TestPodStatus(t *testing.T) {
	virtual := pod(func(p *corev1.Pod) {
		p.Generation = 3
		p.Status.QOSClass = corev1.PodQOSBestEffort
		p.Status.ObservedGeneration = 1
		p.Status.Conditions = []corev1.PodCondition{{Type: "example.com/gate", Status: corev1.ConditionTrue}, {Type: corev1.PodReady, Status: corev1.ConditionFalse}}
	})
	host := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Namespace: "vc-a", Name: HostName("shop", "web-0"), Generation: 9, Annotations: map[string]string{AnnotationGeneration: "3"}},
		Status: corev1.PodStatus{
			ObservedGeneration: 8, Phase: corev1.PodRunning, PodIP: "198.51.100.7", QOSClass: corev1.PodQOSBurstable,
			Conditions: []corev1.PodCondition{
				{Type: corev1.PodReady, Status: corev1.ConditionTrue},
				{Type: "host.example.com/private", Status: corev1.ConditionTrue},
				{Type: corev1.PodScheduled, Status: corev1.ConditionFalse, Message: "0/2 nodes are available: 2 node(s) had untolerated taint {team: other}, x."},
			},
			ContainerStatuses: []corev1.ContainerStatus{{Name: "main", State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{
				Message: "back-off restarting container of vc-a/" + HostName("shop", "web-0"),
			}}}},
		},
	}
	got := PodStatus(virtual, host)
	if got.QOSClass != corev1.PodQOSBestEffort {
		t.Error("qosClass is immutable and must not change")
	}
	if got.ObservedGeneration != 1 {
		t.Errorf("observedGeneration %d before the host has seen the spec", got.ObservedGeneration)
	}
	conditions := map[corev1.PodConditionType]corev1.PodCondition{}
	for _, c := range got.Conditions {
		conditions[c.Type] = c
	}
	if len(conditions) != 3 || conditions["example.com/gate"].Status != corev1.ConditionTrue || conditions[corev1.PodReady].Status != corev1.ConditionTrue {
		t.Errorf("conditions %+v", got.Conditions)
	}
	if m := conditions[corev1.PodScheduled].Message; m != "0/2 nodes are available: 2 node(s) had untolerated taint , x." {
		t.Errorf("message %q", m)
	}
	if m := got.ContainerStatuses[0].State.Waiting.Message; m != "back-off restarting container of shop/web-0" {
		t.Errorf("message %q", m)
	}
	host.Status.ObservedGeneration = 9
	if got := PodStatus(virtual, host); got.ObservedGeneration != 3 {
		t.Errorf("observedGeneration %d", got.ObservedGeneration)
	}
}
