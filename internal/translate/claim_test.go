// Copyright The FastCluster Authors.
// SPDX-License-Identifier: Apache-2.0

package translate

import (
	"reflect"
	"slices"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func TestClaimFields(t *testing.T) {
	known := []string{
		"AccessModes", "Selector", "Resources", "VolumeName", "StorageClassName", "VolumeMode", "DataSource", "DataSourceRef", "VolumeAttributesClassName",
	}
	spec := reflect.TypeFor[corev1.PersistentVolumeClaimSpec]()
	for i := range spec.NumField() {
		if name := spec.Field(i).Name; !slices.Contains(known, name) {
			t.Errorf("Claim does not know the field %s", name)
		}
	}
}

func TestClaim(t *testing.T) {
	claim := func(change func(*corev1.PersistentVolumeClaim)) *corev1.PersistentVolumeClaim {
		c := &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{Namespace: "shop", Name: "data", UID: "u"}}
		c.Spec.Resources.Requests = corev1.ResourceList{corev1.ResourceStorage: resource.MustParse("1Gi")}
		c.Spec.StorageClassName = new("theirs")
		if change != nil {
			change(c)
		}
		return c
	}
	host, problems := Claim(claim(func(c *corev1.PersistentVolumeClaim) { c.Spec.VolumeName = "pvc-u" }), "ours", Options{Namespace: "vc-a"})
	if len(problems) > 0 || *host.Spec.StorageClassName != "ours" || host.Spec.VolumeName != "" || host.Name != HostName("shop", "data") {
		t.Errorf("%v %+v", problems, host)
	}
	for name, change := range map[string]func(*corev1.PersistentVolumeClaim){
		"spec.volumeName":                func(c *corev1.PersistentVolumeClaim) { c.Spec.VolumeName = "disk-of-somebody" },
		"spec.selector":                  func(c *corev1.PersistentVolumeClaim) { c.Spec.Selector = &metav1.LabelSelector{} },
		"spec.dataSource":                func(c *corev1.PersistentVolumeClaim) { c.Spec.DataSource = &corev1.TypedLocalObjectReference{} },
		"spec.dataSourceRef":             func(c *corev1.PersistentVolumeClaim) { c.Spec.DataSourceRef = &corev1.TypedObjectReference{} },
		"spec.volumeAttributesClassName": func(c *corev1.PersistentVolumeClaim) { c.Spec.VolumeAttributesClassName = new("x") },
	} {
		if _, problems := Claim(claim(change), "ours", Options{}); len(problems) != 1 || problems[0].Field != name {
			t.Errorf("%s: %v", name, problems)
		}
	}
}
