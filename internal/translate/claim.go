// Copyright The FastCluster Authors.
// SPDX-License-Identifier: Apache-2.0

package translate

import (
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/validation/field"
)

// VolumeName is the volume name of a bound virtual claim. No PersistentVolume of this name exists.
func VolumeName(virtual *corev1.PersistentVolumeClaim) string { return "pvc-" + string(virtual.UID) }

// Claim returns the host claim. class is the host class to use. A field without a line here has no effect on the host,
// and a test fails when Kubernetes adds one.
func Claim(virtual *corev1.PersistentVolumeClaim, class string, opts Options) (*corev1.PersistentVolumeClaim, field.ErrorList) {
	in, path := virtual.Spec, field.NewPath("spec")
	var problems field.ErrorList
	refuse := func(name string, set bool) {
		if set {
			problems = append(problems, field.Forbidden(path.Child(name), "not supported in this cluster"))
		}
	}
	refuse("selector", in.Selector != nil)
	refuse("dataSource", in.DataSource != nil)
	refuse("dataSourceRef", in.DataSourceRef != nil)
	refuse("volumeAttributesClassName", in.VolumeAttributesClassName != nil && *in.VolumeAttributesClassName != "")
	refuse("volumeName", in.VolumeName != "" && in.VolumeName != VolumeName(virtual))
	if len(problems) > 0 {
		return nil, problems
	}
	return &corev1.PersistentVolumeClaim{ObjectMeta: opts.objectMeta(virtual), Spec: corev1.PersistentVolumeClaimSpec{
		AccessModes:      in.AccessModes,
		VolumeMode:       in.VolumeMode,
		StorageClassName: &class,
		Resources: corev1.VolumeResourceRequirements{Requests: corev1.ResourceList{
			corev1.ResourceStorage: in.Resources.Requests[corev1.ResourceStorage],
		}},
	}}, nil
}

// ClaimStatus returns the part of a host claim status that describes the developer's claim. Messages may name objects of
// the host.
func ClaimStatus(host *corev1.PersistentVolumeClaim) corev1.PersistentVolumeClaimStatus {
	status := corev1.PersistentVolumeClaimStatus{
		Phase: host.Status.Phase, AccessModes: host.Status.AccessModes, Capacity: host.Status.Capacity,
	}
	for _, c := range host.Status.Conditions {
		status.Conditions = append(status.Conditions, corev1.PersistentVolumeClaimCondition{
			Type: c.Type, Status: c.Status, Reason: c.Reason, LastProbeTime: c.LastProbeTime, LastTransitionTime: c.LastTransitionTime,
		})
	}
	return status
}
