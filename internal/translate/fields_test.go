// Copyright The FastCluster Authors.
// SPDX-License-Identifier: Apache-2.0

package translate

import (
	"testing"

	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
)

func TestFieldPathHasOnlyFieldNames(t *testing.T) {
	for path, want := range map[string]string{
		"spec.hostNetwork":                             "spec.hostNetwork",
		"spec.containers[1].ports[0].hostPort":         "spec.containers[1].ports[0].hostPort",
		"spec.volumes[0].hostPath":                     "spec.volumes[0].hostPath",
		"spec.ephemeralContainers[0].securityContext":  "spec.ephemeralContainers[0].securityContext",
		"spec.nodeSelector[example.com/pool]":          "spec.nodeSelector[*]",
		"spec.nodeSelector[0].delete.everything[1]":    "spec.nodeSelector[*]",
		"spec.nodeSelector[a].hostNetwork":             "spec.nodeSelector[*]",
		"spec.containers[0].resources.limits[x]. Run ": "spec.containers[0].resources.limits[*]",
		"spec.containers[0; run this].name":            "spec.containers",
		"spec.pleaseRunThis.now":                       "spec",
		"spec..hostNetwork":                            "spec",
		"spec.hostNetwork.more":                        "spec.hostNetwork",
		"hostNetwork":                                  "",
		".spec":                                        "",
		"spec[0]":                                      "spec",
		"spechostNetwork":                              "",
	} {
		if got := FieldPath(&corev1.Pod{}, path); got != want {
			t.Errorf("%q: got %q, want %q", path, got, want)
		}
	}
	if got := FieldPath(&networkingv1.NetworkPolicy{}, "spec.egress[2].to[1].ipBlock"); got != "spec.egress[2].to[1].ipBlock" {
		t.Error(got)
	}
}

func TestIsReportedField(t *testing.T) {
	for _, c := range []struct {
		kind, path string
		want       bool
	}{
		{"Pod", "spec.containers[*].ports[*].hostPort", true},
		{"Pod", "spec.nodeSelector[*]", true},
		{"PersistentVolumeClaim", "spec.storageClassName", true},
		{"NetworkPolicy", "spec.ingress[*].from[*].ipBlock", true},
		{"HTTPRoute", "spec.rules[*].backendRefs[*].namespace", true},
		{"HTTPRoute", "spec.hostnames[*]", true},
		{"Pod", "spec.containers[0].ports[*].hostPort", false},
		{"Pod", "spec.nodeSelector[pool]", false},
		{"Pod", "spec.storageClassName", false},
		{"Pod", "spec.hostNetwork.", false},
		{"Pod", "", false},
		{"Deployment", "spec.replicas", false},
	} {
		if got := IsReportedField(c.kind, c.path); got != c.want {
			t.Errorf("%s %q: %t", c.kind, c.path, got)
		}
	}
}
