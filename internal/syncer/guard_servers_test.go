// Copyright The FastCluster Authors.
// SPDX-License-Identifier: Apache-2.0

package syncer

import (
	"context"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// TestOnlyTheSyncerWritesTheRecordOfTheDatabase acts as the administrator of the virtual cluster.
func TestOnlyTheSyncerWritesTheRecordOfTheDatabase(t *testing.T) {
	w := newWorld(t)
	record := func(namespace, name string) *corev1.ConfigMap {
		return &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name}, Data: map[string]string{keyEpoch: "7"}}
	}
	refused := func(what string, err error) {
		t.Helper()
		if !apierrors.IsForbidden(err) || !strings.Contains(err.Error(), "only the syncer writes the record of the database") {
			t.Errorf("%s: %v", what, err)
		}
	}
	w.eventually("the administrator cannot create the record", func() bool {
		return apierrors.IsForbidden(w.virtual.Create(t.Context(), record("kube-system", storeName), client.DryRunAll))
	})
	refused("create", w.virtual.Create(t.Context(), record("kube-system", storeName)))

	// The first write of the syncer makes the record.
	w.start()
	live := &corev1.ConfigMap{}
	w.eventually("the syncer has made the record", func() bool {
		return w.virtual.Get(t.Context(), client.ObjectKey{Namespace: "kube-system", Name: storeName}, live) == nil && live.Data[keyEpoch] != ""
	})
	changed := live.DeepCopy()
	changed.Data[keyEpoch] = "7"
	refused("update", w.virtual.Update(t.Context(), changed))
	refused("patch", w.virtual.Patch(t.Context(), changed, client.MergeFrom(live)))
	refused("apply", w.virtual.Patch(t.Context(), &corev1.ConfigMap{
		TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "ConfigMap"}, ObjectMeta: metav1.ObjectMeta{Namespace: "kube-system", Name: storeName},
		Data: map[string]string{keyEpoch: "7"},
	}, client.Apply, client.FieldOwner("administrator"), client.ForceOwnership))
	refused("delete", w.virtual.Delete(t.Context(), live.DeepCopy()))
	refused("delete all", w.virtual.DeleteAllOf(t.Context(), &corev1.ConfigMap{}, client.InNamespace("kube-system"), client.MatchingFields{"metadata.name": storeName}))
	w.must(w.virtual.Get(t.Context(), client.ObjectKeyFromObject(live), changed))
	if changed.UID != live.UID || changed.Data[keyEpoch] == "7" && live.Data[keyEpoch] != "7" {
		t.Errorf("the record was changed: %v", changed.Data)
	}

	// Every other ConfigMap stays free: the same name elsewhere, another name in kube-system, a generated name.
	generated := record("kube-system", "")
	generated.GenerateName = storeName + "-"
	for _, c := range []*corev1.ConfigMap{record(w.namespace, storeName), record("kube-system", storeName+"-2"), generated} {
		w.must(w.virtual.Create(t.Context(), c))
		c.Data[keyEpoch] = "8"
		w.must(w.virtual.Update(t.Context(), c))
		w.must(w.virtual.Delete(context.WithoutCancel(t.Context()), c))
	}
}
