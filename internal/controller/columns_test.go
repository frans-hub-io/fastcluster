// Copyright The FastCluster Authors.
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"encoding/json"
	"fmt"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"

	"github.com/frans-hub-io/fastcluster/internal/names"
)

// row is what kubectl get virtualclusters -o wide prints for one cluster. wide has the names of the columns that need -o wide.
func row(t *testing.T, name string) (cells map[string]string, wide []string) {
	t.Helper()
	clients, err := kubernetes.NewForConfig(hostConfig)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := clients.RESTClient().Get().AbsPath("/apis/fastcluster.franshub.io/v1beta1/virtualclusters/"+name).
		SetHeader("Accept", "application/json;as=Table;v=v1;g=meta.k8s.io").DoRaw(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	table := &metav1.Table{}
	if err := json.Unmarshal(raw, table); err != nil {
		t.Fatal(err)
	}
	if len(table.Rows) != 1 || len(table.Rows[0].Cells) != len(table.ColumnDefinitions) {
		t.Fatalf("table %s", raw)
	}
	cells = map[string]string{}
	for i, column := range table.ColumnDefinitions {
		if value := table.Rows[0].Cells[i]; value != nil {
			cells[column.Name] = fmt.Sprint(value)
		}
		if column.Priority > 0 {
			wide = append(wide, column.Name)
		}
	}
	return cells, wide
}

// TestColumnsShowABrokenCluster has a cluster whose phase stays Ready, because it was ready once, while its API server is away.
func TestColumnsShowABrokenCluster(t *testing.T) {
	h := newHarness(t)
	vc := cluster("columns")
	vc.Spec.Team = "payments"
	vc.Spec.Lifetime.MaxAge = "9d"
	h.create(vc)
	vc = h.ready("columns")
	expires := vc.Status.ExpiresAt.UTC().Format(time.RFC3339)
	want := func(when string, want map[string]string) {
		t.Helper()
		got, _ := row(t, "columns")
		for column, value := range want {
			if got[column] != value {
				t.Errorf("%s: %s is %q, want %q in %v", when, column, got[column], value, got)
			}
		}
	}
	want("ready", map[string]string{"Name": "columns", "Owner": "dev@example.com", "Team": "payments", "Phase": "Ready", "Ready": "True",
		"Expires": expires, "Current": "True", "Paused": "False"})
	if _, wide := row(t, "columns"); fmt.Sprint(wide) != "[Current Paused]" {
		t.Errorf("only with -o wide: %v", wide)
	}

	sts := &appsv1.StatefulSet{}
	h.get(sts, names.SystemNamespace("columns"), names.ComponentAPIServer)
	sts.Status.ReadyReplicas, sts.Status.AvailableReplicas = 0, 0
	if err := api.Status().Update(t.Context(), sts); err != nil {
		t.Fatal(err)
	}
	state := &corev1.ConfigMap{}
	h.get(state, names.SystemNamespace("columns"), names.StateConfigMap)
	state.Data = map[string]string{names.StatePaused: "another database"}
	if err := api.Update(t.Context(), state); err != nil {
		t.Fatal(err)
	}
	h.mustReconcile("columns")
	want("broken", map[string]string{"Phase": "Ready", "Ready": "False", "Paused": "True"})
}
