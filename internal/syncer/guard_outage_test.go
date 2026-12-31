// Copyright The FastCluster Authors.
// SPDX-License-Identifier: Apache-2.0

package syncer

import (
	"context"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	networkingv1 "k8s.io/api/networking/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/frans-hub-io/fastcluster/internal/translate"
)

func (w *world) patch(obj client.Object, change string) {
	w.Helper()
	w.must(w.virtual.Patch(w.Context(), obj, client.RawPatch("application/merge-patch+json", []byte(change))))
}

// TestChangesWhileTheSyncerIsAway changes something of every kind, on both sides, while no syncer runs.
func TestChangesWhileTheSyncerIsAway(t *testing.T) {
	w := newWorld(t)
	secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: w.namespace, Name: "settings"}, Data: map[string][]byte{"k": []byte("1")}}
	w.must(w.virtual.Create(t.Context(), secret))
	w.serve()
	w.copied() // The Pod db, the Service ext and its slice.
	w.pod("web", func(p *corev1.Pod) {
		p.Spec.Containers[0].EnvFrom = []corev1.EnvFromSource{{SecretRef: &corev1.SecretEnvSource{LocalObjectReference: corev1.LocalObjectReference{Name: "settings"}}}}
	})
	w.run("web")
	for _, name := range []string{"changed", "deleted", "lost"} {
		w.must(w.virtual.Create(t.Context(), w.service(name, nil)))
		w.confirmed(name)
	}
	w.claim("data", nil)
	w.bind("data")
	old := w.policy("old", networkingv1.NetworkPolicySpec{PodSelector: metav1.LabelSelector{MatchLabels: map[string]string{"app": "nothing"}}})
	w.eventually("the policy is on the host", func() bool { return w.onHost("old", &networkingv1.NetworkPolicy{}) })
	address, uid := w.virtualService("lost").Spec.ClusterIP, w.hostPod("web").UID

	w.stop()
	w.patch(secret, `{"data":{"k":"Mg=="}}`)
	w.patch(w.virtualService("changed"), `{"spec":{"ports":[{"port":81}]}}`)
	w.must(w.virtual.Delete(t.Context(), w.virtualService("deleted")))
	w.patch(w.virtualClaim("data"), `{"spec":{"resources":{"requests":{"storage":"2Gi"}}}}`)
	w.must(w.virtual.Delete(t.Context(), old))
	w.closeAll()
	w.must(w.virtual.Delete(t.Context(), w.slice("ext")))
	w.must(w.host.Delete(t.Context(), w.hostService("lost")))
	w.patch(w.virtualPod("web"), `{"metadata":{"labels":{"tier":"front"}}}`)
	ready := w.hostPod("web")
	ready.Status.Conditions[0].Status = corev1.ConditionFalse
	w.must(w.host.Status().Update(t.Context(), ready))
	w.start()

	w.eventually("the Pods are closed", func() bool { return w.isolated("web") && w.isolated("db") })
	w.eventually("the new policy is on the host", func() bool { return w.onHost("close", &networkingv1.NetworkPolicy{}) })
	w.eventually("the old policy is gone", func() bool { return !w.onHost("old", &networkingv1.NetworkPolicy{}) })
	w.eventually("the slice is gone", func() bool { return !w.onHost("ext-1", &discoveryv1.EndpointSlice{}) })
	w.eventually("the Secret is new", func() bool {
		copied := &corev1.Secret{}
		return w.onHost("settings", copied) && string(copied.Data["k"]) == "2"
	})
	w.eventually("the Service has the new port", func() bool { h := w.hostService("changed"); return h != nil && h.Spec.Ports[0].Port == 81 })
	w.eventually("the Service is deleted on both sides", func() bool { return w.virtualService("deleted") == nil && w.hostService("deleted") == nil })
	w.eventually("the lost Service is back with its address", func() bool { h := w.hostService("lost"); return h != nil && h.Spec.ClusterIP == address })
	w.eventually("the claim is larger", func() bool {
		size := w.hostClaim("data").Spec.Resources.Requests[corev1.ResourceStorage]
		return size.Cmp(resource.MustParse("2Gi")) == 0
	})
	w.eventually("the label is on the host", func() bool { return w.hostPod("web").Labels[translate.LabelKey("tier")] == "front" })
	w.eventually("the virtual Pod is not ready", func() bool { return condition(w.virtualPod("web"), corev1.PodReady).Status == corev1.ConditionFalse })
	if got := w.hostPod("web"); got.UID != uid || !got.DeletionTimestamp.IsZero() {
		t.Error("the running Pod was replaced")
	}
	if w.virtualClaim("data").Status.Phase != corev1.ClaimBound {
		t.Error("the volume is not bound any more")
	}
}

type unavailable struct {
	next http.RoundTripper
	on   *atomic.Bool
}

func (u unavailable) RoundTrip(r *http.Request) (*http.Response, error) {
	if u.on.Load() {
		return nil, errAway
	}
	return u.next.RoundTrip(r)
}

// TestHostChangesWhileTheVirtualAPIIsAway has a syncer that runs all the time. The process ends when the API server is back,
// and the host starts the next one.
func TestHostChangesWhileTheVirtualAPIIsAway(t *testing.T) {
	w := newWorld(t)
	away := &atomic.Bool{}
	w.transport = func(next http.RoundTripper) http.RoundTripper { return unavailable{next, away} }
	w.start()
	owned := []metav1.OwnerReference{{APIVersion: "apps/v1", Kind: "ReplicaSet", Name: "rs", UID: "11111111-1111-1111-1111-111111111111", Controller: new(true)}}
	for _, name := range []string{"kept", "evicted", "drained"} {
		w.pod(name, func(p *corev1.Pod) { p.OwnerReferences = owned })
		w.run(name)
	}
	uid := w.hostPod("kept").UID

	away.Store(true)
	time.Sleep(2*watchPeriod + time.Second)
	writes := len(w.hostWrites(""))
	evicted := w.hostPod("evicted")
	evicted.Status.Phase, evicted.Status.Reason = corev1.PodFailed, "Evicted"
	w.must(w.host.Status().Update(t.Context(), evicted))
	w.must(w.host.Delete(t.Context(), w.hostPod("drained"), client.GracePeriodSeconds(0)))
	w.must(w.virtual.Delete(t.Context(), w.virtualPod("kept"), client.DryRunAll))
	w.pod("new", nil)
	time.Sleep(2 * time.Second)
	if got := w.hostWrites("")[writes:]; len(got) > 0 {
		t.Errorf("host writes without a virtual API server: %v", got)
	}

	away.Store(false)
	time.Sleep(watchPeriod + time.Second)
	w.stop()
	w.start()
	w.eventually("the eviction is visible", func() bool { return w.virtualPod("evicted").Status.Reason == "Evicted" })
	w.eventually("the drained Pod is gone", func() bool { return w.virtualPod("drained") == nil })
	w.run("new")
	if got := w.hostPod("kept"); got.UID != uid || !got.DeletionTimestamp.IsZero() {
		t.Error("the running Pod was replaced")
	}
	if got := w.virtualPod("kept"); !got.DeletionTimestamp.IsZero() || got.Status.Phase != corev1.PodRunning {
		t.Errorf("the running Pod has the status %+v", got.Status)
	}
}

// TestHostRefusesForAWhile has a host API server that answers no write, as while it restarts or loses its database.
func TestHostRefusesForAWhile(t *testing.T) {
	w := newWorld(t)
	w.start()
	w.pod("kept", nil)
	w.run("kept")
	w.pod("deleted", nil)
	w.run("deleted")
	w.refuse(func(_ string, _ client.Object, host bool) error {
		if host {
			return errAway
		}
		return nil
	})
	w.pod("new", nil)
	w.must(w.virtual.Delete(t.Context(), w.virtualPod("deleted")))
	w.closeAll()
	time.Sleep(3 * time.Second)
	if w.virtualPod("deleted") == nil {
		t.Error("the virtual Pod is gone while the host Pod runs")
	}
	if p := w.virtualPod("new"); p.Status.Phase != corev1.PodPending {
		t.Errorf("a Pod that waits for the host is %s", p.Status.Phase)
	}
	w.refuse(func(string, client.Object, bool) error { return nil })
	w.within(time.Minute, "the running Pod is closed", func() bool { return w.isolated("kept") })
	w.kubeletStop("deleted")
	w.gone("deleted")
	w.within(time.Minute, "the new Pod is on the host", func() bool { return w.hostPod("new") != nil })
	if err := w.virtual.Get(context.Background(), client.ObjectKey{Namespace: w.namespace, Name: "new"}, &corev1.Pod{}); err != nil {
		t.Error(err)
	}
}
