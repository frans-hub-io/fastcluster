// Copyright The FastCluster Authors.
// SPDX-License-Identifier: Apache-2.0

package translate

import (
	"slices"
	"strconv"
	"strings"

	corev1 "k8s.io/api/core/v1"
)

// AnnotationGeneration is the generation of the virtual Pod from which the host spec was made.
const AnnotationGeneration = downwardPrefix + "generation"

// hostConditions are the Pod conditions that the host decides. Others belong to the virtual cluster.
var hostConditions = []corev1.PodConditionType{
	corev1.PodScheduled, corev1.PodReadyToStartContainers, corev1.PodInitialized, corev1.ContainersReady, corev1.PodReady, corev1.DisruptionTarget,
}

// PodStatus returns the status of the virtual Pod for the current state of its host Pod.
//
// qosClass stays as the virtual API server set it: the field is immutable, and the host value differs when the host
// LimitRange adds defaults. Resource fields are left out for the same reason.
func PodStatus(virtual, host *corev1.Pod) corev1.PodStatus {
	text := strings.NewReplacer(host.Name, virtual.Name, host.Namespace, virtual.Namespace)
	out := *virtual.Status.DeepCopy()
	in := host.Status.DeepCopy()

	out.Phase, out.Reason, out.Message = in.Phase, in.Reason, text.Replace(in.Message)
	out.HostIP, out.HostIPs, out.PodIP, out.PodIPs, out.StartTime = in.HostIP, in.HostIPs, in.PodIP, in.PodIPs, in.StartTime
	out.InitContainerStatuses = containerStatuses(in.InitContainerStatuses, containerNames(virtual.Spec.InitContainers), text)
	out.ContainerStatuses = containerStatuses(in.ContainerStatuses, containerNames(virtual.Spec.Containers), text)
	var ephemeral []string
	for _, c := range virtual.Spec.EphemeralContainers {
		ephemeral = append(ephemeral, c.Name)
	}
	out.EphemeralContainerStatuses = containerStatuses(in.EphemeralContainerStatuses, ephemeral, text)

	// Generations of the two objects are unrelated. The host has seen the virtual generation recorded in the
	// annotation once it has observed its own current one.
	observed := virtual.Status.ObservedGeneration
	if in.ObservedGeneration == host.Generation {
		if generation, err := strconv.ParseInt(host.Annotations[AnnotationGeneration], 10, 64); err == nil {
			observed = generation
		}
	}
	out.ObservedGeneration = observed

	out.Conditions = slices.DeleteFunc(out.Conditions, func(c corev1.PodCondition) bool { return slices.Contains(hostConditions, c.Type) })
	for _, c := range in.Conditions {
		if !slices.Contains(hostConditions, c.Type) {
			continue
		}
		c.ObservedGeneration = observed
		c.Message = text.Replace(c.Message)
		if c.Type == corev1.PodScheduled && c.Status == corev1.ConditionFalse {
			c.Message = WithoutBraces(c.Message)
		}
		out.Conditions = append(out.Conditions, c)
	}
	return out
}

func containerNames(in []corev1.Container) []string {
	var out []string
	for _, c := range in {
		out = append(out, c.Name)
	}
	return out
}

// containerStatuses leaves out containers that the host added, such as those of a service mesh.
func containerStatuses(in []corev1.ContainerStatus, known []string, text *strings.Replacer) []corev1.ContainerStatus {
	var out []corev1.ContainerStatus
	for _, s := range in {
		if !slices.Contains(known, s.Name) {
			continue
		}
		out = append(out, corev1.ContainerStatus{
			Name: s.Name, State: containerState(s.State, text), LastTerminationState: containerState(s.LastTerminationState, text),
			Ready: s.Ready, RestartCount: s.RestartCount, Image: s.Image, ImageID: s.ImageID, ContainerID: s.ContainerID, Started: s.Started,
			VolumeMounts: s.VolumeMounts, User: s.User, StopSignal: s.StopSignal,
		})
	}
	return out
}

// containerState replaces host names in what the kubelet reports. A termination message is the container's own text.
func containerState(in corev1.ContainerState, text *strings.Replacer) corev1.ContainerState {
	if in.Waiting != nil {
		in.Waiting.Message = text.Replace(in.Waiting.Message)
	}
	return in
}

// WithoutBraces removes the taints in braces from a message of the scheduler. They describe other users of the nodes.
func WithoutBraces(s string) string {
	var b strings.Builder
	depth := 0
	for _, r := range s {
		switch {
		case r == '{':
			depth++
		case r == '}' && depth > 0:
			depth--
		case depth == 0:
			b.WriteRune(r)
		}
	}
	return strings.Join(strings.Fields(b.String()), " ")
}
