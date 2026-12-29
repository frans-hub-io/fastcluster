// Copyright The FastCluster Authors.
// SPDX-License-Identifier: Apache-2.0

package translate

import (
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/util/validation/field"
)

// DefaultRequests and DefaultLimits apply to containers without their own values. The host LimitRange has the same
// ones as a second barrier.
var (
	DefaultRequests = corev1.ResourceList{
		corev1.ResourceCPU:              resource.MustParse("50m"),
		corev1.ResourceMemory:           resource.MustParse("128Mi"),
		corev1.ResourceEphemeralStorage: resource.MustParse("100Mi"),
	}
	DefaultLimits = corev1.ResourceList{
		corev1.ResourceCPU:              resource.MustParse("500m"),
		corev1.ResourceMemory:           resource.MustParse("512Mi"),
		corev1.ResourceEphemeralStorage: resource.MustParse("1Gi"),
	}
)

// resources gives every container a request and a limit that the budget can count. Zero means "not set" here: the
// quota counts a zero limit as nothing, while the kubelet reads it as "no limit".
//
// Extended resources and huge pages are rejected, because the budget does not cover them.
func (t *translator) resources(path *field.Path, in corev1.ResourceRequirements) corev1.ResourceRequirements {
	check := func(p *field.Path, list corev1.ResourceList) corev1.ResourceList {
		out := corev1.ResourceList{}
		for name, value := range list {
			switch _, known := DefaultLimits[name]; {
			case !known:
				t.deny(p.Key(string(name)), "not covered by the budget")
			case value.Sign() < 0:
				t.deny(p.Key(string(name)), "must not be negative")
			case value.Sign() > 0:
				out[name] = value.DeepCopy()
			}
		}
		return out
	}
	out := corev1.ResourceRequirements{
		Requests: check(path.Child("requests"), take(&in.Requests)),
		Limits:   check(path.Child("limits"), take(&in.Limits)),
	}
	t.leftovers(path, in)
	for name := range DefaultLimits {
		request, hasRequest := out.Requests[name]
		limit, hasLimit := out.Limits[name]
		if !hasLimit {
			limit = DefaultLimits[name].DeepCopy()
			if hasRequest && request.Cmp(limit) > 0 {
				limit = request.DeepCopy()
			}
			out.Limits[name] = limit
		}
		if !hasRequest {
			request = DefaultRequests[name].DeepCopy()
			if request.Cmp(limit) > 0 {
				request = limit.DeepCopy()
			}
			out.Requests[name] = request
		}
	}
	return out
}
