// Copyright The FastCluster Authors.
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	eventsv1 "k8s.io/api/events/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/frans-hub-io/fastcluster/internal/names"
	"github.com/frans-hub-io/fastcluster/internal/testenv"
)

func TestConsoleReadsOnlyTheKubeconfig(t *testing.T) {
	h := newHarness(t)
	h.create(cluster("console"))
	h.ready("console")
	ctx := t.Context()
	asConsole, err := client.New(testenv.As(hostConfig, operatorNamespace, "fastcluster-console"), client.Options{Scheme: api.Scheme()})
	if err != nil {
		t.Fatal(err)
	}
	system := names.SystemNamespace("console")
	if err := asConsole.Get(ctx, client.ObjectKey{Namespace: system, Name: names.KubeconfigSecret}, &corev1.Secret{}); err != nil {
		t.Errorf("the kubeconfig: %v", err)
	}
	refused(t, "read the CA keys", "forbidden", asConsole.Get(ctx, client.ObjectKey{Namespace: system, Name: names.PKISecret}, &corev1.Secret{}))
	refused(t, "list Secrets", "forbidden", asConsole.List(ctx, &corev1.SecretList{}, client.InNamespace(system)))
	refused(t, "read a Secret of the developer", "forbidden", asConsole.Get(ctx, client.ObjectKey{Namespace: names.WorkloadNamespace("console"), Name: names.KubeconfigSecret}, &corev1.Secret{}))
}

func TestConsoleChangesOnlyTheActivityAndTheOwner(t *testing.T) {
	ctx := t.Context()
	if err := testenv.InstallConsole(ctx, api, filepath.Join("..", "..")); err != nil {
		t.Fatal(err)
	}
	asConsole, err := client.New(testenv.As(hostConfig, operatorNamespace, "fastcluster-console"), client.Options{Scheme: api.Scheme()})
	if err != nil {
		t.Fatal(err)
	}
	vc := cluster("console-scope")
	vc.Labels = map[string]string{"kept": "yes"}
	vc.Annotations = map[string]string{"example.com/note": "kept"}
	vc.Finalizers = []string{"example.com/kept"}
	if err := asConsole.Create(ctx, vc); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = api.Patch(context.Background(), vc, client.RawPatch(types.MergePatchType, []byte(`{"metadata":{"finalizers":null}}`)))
		_ = api.Delete(context.Background(), vc)
	})
	patch := func(body string, opts ...client.PatchOption) error {
		return asConsole.Patch(ctx, vc.DeepCopy(), client.RawPatch(types.MergePatchType, []byte(body)), opts...)
	}
	const fewerPods = `{"spec":{"budget":{"pods":5}}}`
	for i := 0; patch(fewerPods, client.DryRunAll) == nil; i++ {
		if i == 100 {
			t.Fatal("the policy has no effect")
		}
		time.Sleep(100 * time.Millisecond)
	}
	for _, body := range []string{
		`{"metadata":{"annotations":{"fastcluster.franshub.io/last-activity":"2026-01-02T03:04:05Z"}}}`,
		`{"metadata":{"annotations":{"fastcluster.franshub.io/last-activity":"2026-01-03T03:04:05Z"}}}`,
		`{"spec":{"owner":{"kind":"User","name":"next@example.com"}}}`,
		`{"metadata":{"annotations":{"fastcluster.franshub.io/last-activity":"2026-01-04T03:04:05Z"}},"spec":{"owner":{"kind":"Team","name":"payments"},"team":"payments"}}`,
		`{"spec":{"owner":{"kind":"Robot","name":"ci"}}}`,
	} {
		if err := patch(body); err != nil {
			t.Errorf("%s: %v", body, err)
		}
	}
	for body, reason := range map[string]string{
		fewerPods:                      "only the owner",
		`{"spec":{"team":"shipping"}}`: "cannot change once it is set",
		`{"spec":{"owner":{"kind":"User","name":"next@example.com"},"team":null}}`:                       "cannot change once it is set",
		`{"spec":{"budget":{"cpu":"64"}}}`:                                                               "only the owner",
		`{"metadata":{"annotations":{"example.com/note":"changed"}}}`:                                    "only the annotation",
		`{"metadata":{"annotations":{"example.com/note":null}}}`:                                         "only the annotation",
		`{"metadata":{"annotations":{"example.com/new":"x"}}}`:                                           "only the annotation",
		`{"metadata":{"labels":{"kept":"no"}}}`:                                                          "may not change labels",
		`{"metadata":{"labels":{"new":"x"}}}`:                                                            "may not change labels",
		`{"metadata":{"finalizers":null}}`:                                                               "may not change labels",
		`{"metadata":{"ownerReferences":[{"apiVersion":"v1","kind":"Namespace","name":"x","uid":"x"}]}}`: "may not change labels",
	} {
		refused(t, body, reason, patch(body))
	}
	if err := api.Patch(ctx, vc.DeepCopy(), client.RawPatch(types.MergePatchType, []byte(`{"metadata":{"labels":{"kept":"no"}}}`))); err != nil {
		t.Errorf("an administrator: %v", err)
	}
}

func TestEventsFollowTheReadyCondition(t *testing.T) {
	h := newHarness(t)
	h.create(cluster("events"))
	h.ready("events")
	h.mustReconcile("events")
	var got []string
	for len(h.events.Events) > 0 {
		got = append(got, <-h.events.Events)
	}
	if len(got) == 0 || !strings.Contains(got[len(got)-1], "Normal Available") {
		t.Fatalf("want a last event for the ready cluster, got %q", got)
	}
	for i := 1; i < len(got); i++ {
		if got[i] == got[i-1] {
			t.Errorf("the same event twice: %q", got[i])
		}
	}
}

func TestOperatorMayWriteEventsButNothingElseInDefault(t *testing.T) {
	event := &eventsv1.Event{
		ObjectMeta:          metav1.ObjectMeta{Namespace: "default", GenerateName: "vc-"},
		EventTime:           metav1.NewMicroTime(time.Now()),
		ReportingController: "fastcluster", ReportingInstance: "x", Action: "Reconcile", Reason: "Available", Type: "Normal",
		Regarding: corev1.ObjectReference{Kind: "VirtualCluster", Name: "x"},
	}
	if err := asOperator.Create(t.Context(), event); err != nil {
		t.Errorf("an event: %v", err)
	}
	refused(t, "create a ServiceAccount in default", "does not belong to a virtual cluster",
		asOperator.Create(t.Context(), &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "x"}}))
}
