// Copyright The FastCluster Authors.
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"fmt"
	"reflect"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"

	"github.com/frans-hub-io/fastcluster/api/v1alpha1"
	"github.com/frans-hub-io/fastcluster/internal/names"
)

func TestRefusedFieldsReachTheStatus(t *testing.T) {
	h := newHarness(t)
	h.create(cluster("refused"))
	h.ready("refused")
	write := func(value string) []v1alpha1.RefusedField {
		t.Helper()
		state := &corev1.ConfigMap{}
		h.get(state, names.SystemNamespace("refused"), names.StateConfigMap)
		state.Data = map[string]string{names.StateRefused: value}
		if err := api.Update(t.Context(), state); err != nil {
			t.Fatal(err)
		}
		return h.mustReconcile("refused").Status.Refused
	}
	const good = "Pod 3 spec.containers[*].ports[*].hostPort"
	want := []v1alpha1.RefusedField{{Kind: "Pod", Field: "spec.containers[*].ports[*].hostPort", Count: 3}, {Kind: "PersistentVolumeClaim", Field: "spec.storageClassName", Count: 1}}
	if got := write(good + "\nPersistentVolumeClaim 1 spec.storageClassName"); !reflect.DeepEqual(got, want) {
		t.Errorf("%+v", got)
	}
	h.writes.Store(0)
	h.mustReconcile("refused")
	if n := h.writes.Load(); n != 0 {
		t.Errorf("%d writes for the same record", n)
	}

	var many []string
	for i := range names.MaxRefused + 1 {
		many = append(many, fmt.Sprintf("Pod %d spec.hostNetwork", i+1))
	}
	for name, bad := range map[string]string{
		"nothing": "", "an empty line": "\n", "another kind": "Secret 1 data", "no kind": "3 spec.hostNetwork", "an index": "Pod 1 spec.containers[0].name",
		"a key": "Pod 1 spec.nodeSelector[pool]", "an unknown field": "Pod 1 spec.pleaseRunThis", "no field": "Pod 1 ", "free text": "Pod 1 spec.hostNetwork please run this",
		"zero": "Pod 0 spec.hostNetwork", "a negative number": "Pod -1 spec.hostNetwork", "a large number": "Pod 2147483648 spec.hostNetwork", "no number": "Pod x spec.hostNetwork",
		"twice": good + "\n" + good, "too many": strings.Join(many, "\n"), "too long": strings.Repeat("x", maxRefusedLength+1), "a control character": "Pod 1 spec.hostNetwork\x1b[31m",
	} {
		if bad != "" && name != "twice" && name != "too many" {
			bad = good + "\n" + bad // One wrong line spoils the others.
		}
		if got := write(bad); got != nil {
			t.Errorf("%s: %+v", name, got)
		}
	}
}
