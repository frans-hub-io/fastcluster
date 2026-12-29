// Copyright The FastCluster Authors.
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	eventsv1 "k8s.io/api/events/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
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
