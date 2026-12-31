// Copyright The FastCluster Authors.
// SPDX-License-Identifier: Apache-2.0

package syncer

import (
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/frans-hub-io/fastcluster/internal/names"
)

// TestTheHostIsRestored puts the host back to an earlier state, as a restore of its etcd does, while the virtual database keeps
// its newer one. It records what happens today: the cluster pauses, and it goes on only when somebody writes the record of the host.
func TestTheHostIsRestored(t *testing.T) {
	w := newWorld(t)
	state := client.ObjectKey{Namespace: names.SystemNamespace(w.Name), Name: names.StateConfigMap}
	record := func() *corev1.ConfigMap {
		t.Helper()
		c := &corev1.ConfigMap{}
		w.must(w.host.Get(t.Context(), state, c))
		return c
	}
	epoch := func() string {
		t.Helper()
		c := &corev1.ConfigMap{}
		w.must(w.virtual.Get(t.Context(), client.ObjectKey{Namespace: "kube-system", Name: storeName}, c))
		return c.Data[keyEpoch]
	}
	write := func(data map[string]string) {
		t.Helper()
		c := record()
		c.Data = data
		w.must(w.host.Update(t.Context(), c))
	}

	w.start()
	w.pod("kept", nil)
	kept := w.run("kept")
	w.pod("ended", nil)
	w.run("ended")
	uid := w.hostPod("kept").UID

	// The backup of the host.
	before, ended := record().Data, w.hostPod("ended").DeepCopy()

	// Life goes on: one Pod ends, one Pod and one volume are new, and the epoch grows.
	w.must(w.virtual.Delete(t.Context(), w.virtualPod("ended")))
	w.kubeletStop("ended")
	w.gone("ended")
	w.pod("new", nil)
	w.run("new")
	w.claim("data", nil)
	w.bind("data")
	advance(t, w.sweeper.Pods.Guard, 2)
	w.stop()

	// The restore of the host.
	w.must(w.host.Delete(t.Context(), w.hostPod("new"), client.GracePeriodSeconds(0)))
	claim := w.hostClaim("data")
	w.dropFinalizers(w.host, claim)
	w.must(client.IgnoreNotFound(w.host.Delete(t.Context(), claim)))
	ended.ObjectMeta = metav1.ObjectMeta{Namespace: ended.Namespace, Name: ended.Name, Labels: ended.Labels, Annotations: ended.Annotations}
	ended.Spec.NodeName = ""
	w.must(w.host.Create(t.Context(), ended))
	write(before)
	newest := epoch()

	paused := func() bool { return record().Data[keyPaused] == "the virtual database is an older copy" }
	for _, when := range []string{"after the restore", "after a restart"} {
		w.start()
		w.eventually("the syncer pauses "+when, func() bool { return paused() && w.sweeper.Pods.Guard.Paused() != "" })
		advance(t, w.sweeper.Pods.Guard, 3)
		if !paused() || epoch() != newest || record().Data[keyEpoch] != before[keyEpoch] {
			t.Errorf("%s: virtual epoch %s, record %v", when, epoch(), record().Data)
		}
		if when == "after the restore" {
			w.stop()
		}
	}
	host := w.hostPod("kept")
	host.Status.Conditions[0].Status = corev1.ConditionFalse
	w.must(w.host.Status().Update(t.Context(), host))
	w.eventually("the status is still copied", func() bool { return condition(w.virtualPod("kept"), corev1.PodReady).Status == corev1.ConditionFalse })
	w.pod("later", nil)
	w.must(w.virtual.Delete(t.Context(), kept))
	time.Sleep(2 * time.Second)
	if w.hostPod("later") != nil || !w.hostPod("kept").DeletionTimestamp.IsZero() || w.hostPod("kept").UID != uid {
		t.Error("the paused syncer has changed Pods of the host")
	}
	if p := w.virtualPod("new"); p.Status.Phase != corev1.PodRunning || w.virtualClaim("data").Status.Phase != corev1.ClaimBound {
		t.Errorf("the paused syncer has changed objects that the host has lost: %+v", p.Status)
	}

	// An administrator writes the epoch of the virtual database into the record of the host.
	w.stop()
	write(map[string]string{keySystem: before[keySystem], keyEpoch: newest, keyNext: newest})
	w.start()
	w.eventually("the syncer goes on", func() bool { return w.sweeper.Pods.Guard.Writable() && record().Data[keyPaused] == "" })
	w.eventually("the waiting Pod is on the host", func() bool { return w.hostPod("later") != nil })
	w.kubeletStop("kept")
	w.gone("kept")
	w.eventually("the Pod that the host has lost has failed", func() bool {
		p := w.virtualPod("new")
		return p == nil || p.Status.Phase == corev1.PodFailed && p.Status.Reason == reasonHostLost
	})
	w.eventually("the volume that the host has lost is Lost", func() bool { return w.virtualClaim("data").Status.Phase == corev1.ClaimLost })
	w.eventually("the Pod that had ended is held", func() bool {
		w.must(w.sweeper.Pods.Guard.report(t.Context()))
		return strings.HasPrefix(record().Data[names.StateHeld], "Pod "+ended.Name+" ") && record().Data[names.StateHeldCount] == "1"
	})
	if p := w.hostPod("ended"); p == nil || !p.DeletionTimestamp.IsZero() {
		t.Error("the held Pod was deleted")
	}
}

// TestTheHostIsRestoredWithinOneStep: a backup is accepted only until the next step of the epoch, so for less than a minute.
func TestTheHostIsRestoredWithinOneStep(t *testing.T) {
	for steps, writable := range map[int]bool{0: true, 1: false, 2: false} {
		s := newStores("db")
		advance(t, s.process(&breaker{n: -1}), 5)
		key := client.ObjectKey{Namespace: names.SystemNamespace("a"), Name: names.StateConfigMap}
		backup, now := &corev1.ConfigMap{}, &corev1.ConfigMap{}
		if err := s.host.Get(t.Context(), key, backup); err != nil {
			t.Fatal(err)
		}
		advance(t, s.process(&breaker{n: -1}), steps)
		if err := s.host.Get(t.Context(), key, now); err != nil {
			t.Fatal(err)
		}
		now.Data = backup.Data
		if err := s.host.Update(t.Context(), now); err != nil {
			t.Fatal(err)
		}
		g := s.process(&breaker{n: -1})
		advance(t, g, 1)
		if g.Writable() != writable {
			t.Errorf("a backup %d steps old: writable %v, %s", steps, g.Writable(), g.Paused())
		}
	}
}
