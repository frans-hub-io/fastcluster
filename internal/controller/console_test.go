// Copyright The FastCluster Authors.
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	coordinationv1 "k8s.io/api/coordination/v1"
	corev1 "k8s.io/api/core/v1"
	eventsv1 "k8s.io/api/events/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/frans-hub-io/fastcluster/internal/names"
	"github.com/frans-hub-io/fastcluster/internal/testenv"
)

func TestConsoleReadsNoSecret(t *testing.T) {
	h := newHarness(t)
	vc := h.create(cluster("console"))
	h.ready("console")
	ctx := t.Context()
	asConsole, err := client.New(testenv.As(hostConfig, operatorNamespace, "fastcluster-console"), client.Options{Scheme: api.Scheme()})
	if err != nil {
		t.Fatal(err)
	}
	system := names.SystemNamespace("console")
	read := func() error {
		return asConsole.Get(ctx, client.ObjectKey{Namespace: system, Name: names.KubeconfigSecret}, &corev1.Secret{})
	}
	refused(t, "read the kubeconfig", "forbidden", read())

	role := &rbacv1.ClusterRole{
		ObjectMeta: metav1.ObjectMeta{Name: "earlier-console-kubeconfig"},
		Rules:      []rbacv1.PolicyRule{{APIGroups: []string{""}, Resources: []string{"secrets"}, ResourceNames: []string{names.KubeconfigSecret}, Verbs: []string{"get"}}},
	}
	earlier := &rbacv1.RoleBinding{
		ObjectMeta: metav1.ObjectMeta{Namespace: system, Name: "console", Labels: map[string]string{names.LabelClusterUID: string(vc.UID)}},
		RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: role.Name},
		Subjects:   []rbacv1.Subject{{Kind: "ServiceAccount", Namespace: operatorNamespace, Name: "fastcluster-console"}},
	}
	for _, obj := range []client.Object{role, earlier} {
		if err := api.Create(ctx, obj); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() { _ = api.Delete(context.Background(), role) })
	err = wait.PollUntilContextTimeout(ctx, 50*time.Millisecond, 10*time.Second, true, func(context.Context) (bool, error) { return read() == nil, nil })
	if err != nil {
		t.Fatalf("the earlier binding has no effect: %v", err)
	}
	h.mustReconcile("console")
	if err := api.Get(ctx, client.ObjectKeyFromObject(earlier), earlier); !apierrors.IsNotFound(err) {
		t.Errorf("the earlier binding: %v", err)
	}
	kept := &rbacv1.RoleBindingList{}
	if err := api.List(ctx, kept, client.InNamespace(system)); err != nil || len(kept.Items) != 2 {
		t.Errorf("want the bindings of the operator and the syncer, got %d: %v", len(kept.Items), err)
	}
	h.writes.Store(0)
	h.mustReconcile("console")
	if n := h.writes.Load(); n != 0 {
		t.Errorf("%d writes for an unchanged cluster", n)
	}
	err = wait.PollUntilContextTimeout(ctx, 50*time.Millisecond, 10*time.Second, true, func(context.Context) (bool, error) { return apierrors.IsForbidden(read()), nil })
	if err != nil {
		t.Errorf("the console still reads the kubeconfig: %v", err)
	}
}

func TestConsoleRenewsOnlyItsLease(t *testing.T) {
	ctx := t.Context()
	if err := testenv.InstallConsole(ctx, api, filepath.Join("..", "..")); err != nil {
		t.Fatal(err)
	}
	asConsole, err := client.New(testenv.As(hostConfig, operatorNamespace, "fastcluster-console"), client.Options{Scheme: api.Scheme()})
	if err != nil {
		t.Fatal(err)
	}
	lease := func(name string) *coordinationv1.Lease {
		return &coordinationv1.Lease{ObjectMeta: metav1.ObjectMeta{Namespace: operatorNamespace, Name: name}}
	}
	own, other := lease("fastcluster-console"), lease("not-the-console")
	for _, obj := range []*coordinationv1.Lease{own, other} {
		if err := api.Create(ctx, obj); client.IgnoreAlreadyExists(err) != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = api.Delete(context.Background(), obj) })
	}
	err = wait.PollUntilContextTimeout(ctx, 50*time.Millisecond, 10*time.Second, true, func(context.Context) (bool, error) {
		return asConsole.Get(ctx, client.ObjectKeyFromObject(own), own) == nil, nil
	})
	if err != nil {
		t.Fatal("the console cannot read its Lease")
	}
	own.Spec.RenewTime = new(metav1.NewMicroTime(time.Now()))
	if err := asConsole.Update(ctx, own); err != nil {
		t.Errorf("the console cannot renew its Lease: %v", err)
	}
	for what, err := range map[string]error{
		"reads another Lease":    asConsole.Get(ctx, client.ObjectKeyFromObject(other), lease("")),
		"changes another Lease":  asConsole.Update(ctx, other),
		"creates a Lease":        asConsole.Create(ctx, lease("new")),
		"deletes its Lease":      asConsole.Delete(ctx, own),
		"reads the signing key":  asConsole.Get(ctx, client.ObjectKey{Namespace: operatorNamespace, Name: names.CredentialKeySecret}, &corev1.Secret{}),
		"lists Secrets anywhere": asConsole.List(ctx, &corev1.SecretList{}),
	} {
		if !apierrors.IsForbidden(err) {
			t.Errorf("the console %s: %v", what, err)
		}
	}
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
