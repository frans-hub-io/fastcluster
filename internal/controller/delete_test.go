// Copyright The FastCluster Authors.
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"fmt"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/frans-hub-io/fastcluster/api/v1beta1"
	"github.com/frans-hub-io/fastcluster/internal/names"
	"github.com/frans-hub-io/fastcluster/internal/translate"
)

// slowPod is a translated Pod on a node that asks for a day to stop.
func (h *harness) slowPod(c client.Client, cluster, name string) error {
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Namespace: names.WorkloadNamespace(cluster), Name: name},
		Spec: corev1.PodSpec{
			ServiceAccountName: names.WorkloadServiceAccount, AutomountServiceAccountToken: new(false), TerminationGracePeriodSeconds: new(int64(86400)),
			Containers: []corev1.Container{{Name: "c", Image: "x", Resources: corev1.ResourceRequirements{Limits: translate.DefaultLimits}}},
		},
	}
	if err := c.Create(h.t.Context(), pod); err != nil {
		return err
	}
	// The API server removes a Pod without a node at once.
	if err := api.SubResource("binding").Create(h.t.Context(), pod, &corev1.Binding{Target: corev1.ObjectReference{Kind: "Node", Name: "n"}}); err != nil {
		return err
	}
	// A deletion starts from the cache of the API server. While the node is missing there, the Pod gets no time to stop.
	cached := &client.GetOptions{Raw: &metav1.GetOptions{ResourceVersion: "0"}}
	for range 500 {
		seen := &corev1.Pod{}
		if err := api.Get(h.t.Context(), client.ObjectKeyFromObject(pod), seen, cached); client.IgnoreNotFound(err) != nil {
			return err
		}
		if seen.Spec.NodeName != "" {
			return nil
		}
		time.Sleep(10 * time.Millisecond)
	}
	h.t.Fatalf("the cache of the API server does not show the node of %s", name)
	return nil
}

func (h *harness) mustSlowPod(cluster, name string) {
	h.t.Helper()
	if err := h.slowPod(api, cluster, name); err != nil {
		h.t.Fatal(err)
	}
}

// stops checks that a Pod is stopping and has at most the time of stopGrace.
func (h *harness) stops(cluster, name string) {
	h.t.Helper()
	pod := &corev1.Pod{}
	h.get(pod, names.WorkloadNamespace(cluster), name)
	if pod.DeletionTimestamp.IsZero() {
		h.t.Errorf("%s does not stop", name)
	} else if grace := *pod.DeletionGracePeriodSeconds; grace > stopGrace || time.Until(pod.DeletionTimestamp.Time) > stopGrace*time.Second {
		h.t.Errorf("%s has %d seconds to stop", name, grace)
	}
}

// later moves the clock past the time that a deletion leaves to requests of the syncer.
func (h *harness) later() { h.now = h.now.Add(revokeWait) }

func TestSlowPodsDoNotDelayTheDeletion(t *testing.T) {
	for _, policy := range []v1beta1.RetentionPolicy{v1beta1.Retain, v1beta1.Delete} {
		t.Run(string(policy), func(t *testing.T) {
			h := newHarness(t)
			name := "slow-" + strings.ToLower(string(policy))
			vc := cluster(name)
			vc.Spec.DeletionPolicy.PersistentVolumeClaims = policy
			h.create(vc)
			h.ready(name)
			workload := names.WorkloadNamespace(name)
			syncer := h.syncer(name)
			claim := &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{Namespace: workload, Name: "data"}, Spec: corev1.PersistentVolumeClaimSpec{
				AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
				Resources:   corev1.VolumeResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceStorage: resource.MustParse("1Mi")}},
			}}
			if err := api.Create(t.Context(), claim); err != nil {
				t.Fatal(err)
			}
			h.mustSlowPod(name, "running")
			h.mustSlowPod(name, "stopping")
			if err := api.Delete(t.Context(), &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: workload, Name: "stopping"}}); err != nil {
				t.Fatal(err)
			}
			if err := h.slowPod(syncer, name, "of-the-syncer"); err != nil {
				t.Fatalf("control: the syncer creates Pods: %v", err)
			}

			if err := api.Delete(t.Context(), vc); err != nil {
				t.Fatal(err)
			}
			h.mustReconcile(name)
			for _, pod := range []string{"running", "stopping", "of-the-syncer"} {
				h.stops(name, pod)
			}
			var err error
			for range 50 { // The API server learns of a removed binding a moment later.
				if err = h.slowPod(syncer, name, "too-late"); err != nil {
					break
				}
				_ = api.Delete(t.Context(), &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: workload, Name: "too-late"}}, client.GracePeriodSeconds(0))
				time.Sleep(100 * time.Millisecond)
			}
			refused(t, "a new Pod of the syncer", "forbidden", err)

			ns := &corev1.Namespace{}
			h.get(ns, "", workload)
			if !ns.DeletionTimestamp.IsZero() {
				t.Error("the namespace goes before the syncer has lost its rights for certain")
			}
			h.mustSlowPod(name, "in-between")
			h.later()
			h.mustReconcile(name)
			h.stops(name, "in-between")
			h.get(ns, "", workload)
			if !ns.DeletionTimestamp.IsZero() {
				t.Error("the namespace goes before its Pods have stopped")
			}

			// The kubelet removes the Pods when they have stopped.
			if err := api.DeleteAllOf(t.Context(), &corev1.Pod{}, client.InNamespace(workload), client.GracePeriodSeconds(0)); err != nil {
				t.Fatal(err)
			}
			if err := h.reconcile(name); err != nil {
				t.Fatal(err)
			}
			h.get(ns, "", workload)
			if deleted := !ns.DeletionTimestamp.IsZero(); deleted != (policy == v1beta1.Delete) {
				t.Errorf("the namespace is deleted: %v", deleted)
			}
			h.get(&corev1.PersistentVolumeClaim{}, workload, "data")
		})
	}
}

// TestDeletionWaitsAfterTheSyncer looks again at once, as the operator does when it sees that the binding of the syncer is
// gone, and with another process of the operator.
func TestDeletionWaitsAfterTheSyncer(t *testing.T) {
	for _, policy := range []v1beta1.RetentionPolicy{v1beta1.Retain, v1beta1.Delete} {
		t.Run(string(policy), func(t *testing.T) {
			h := newHarness(t)
			vc := cluster("pause-" + strings.ToLower(string(policy)))
			vc.Spec.DeletionPolicy.PersistentVolumeClaims = policy
			h.create(vc)
			h.ready(vc.Name)
			workload := names.WorkloadNamespace(vc.Name)
			claim := &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{Namespace: workload, Name: "data"}, Spec: corev1.PersistentVolumeClaimSpec{
				AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
				Resources:   corev1.VolumeResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceStorage: resource.MustParse("1Mi")}},
			}}
			if err := api.Create(t.Context(), claim); err != nil {
				t.Fatal(err)
			}
			if err := api.Delete(t.Context(), vc); err != nil {
				t.Fatal(err)
			}
			h.mustReconcile(vc.Name)
			began := h.now
			ns := &corev1.Namespace{}
			for _, after := range []time.Duration{0, time.Second, revokeWait - time.Millisecond} {
				h = newHarness(t)
				h.now = began.Add(after)
				seen := h.mustReconcile(vc.Name)
				h.get(ns, "", workload)
				if !ns.DeletionTimestamp.IsZero() || ns.Labels[names.LabelRetained] == "true" {
					t.Fatalf("the namespace is finished %s after the syncer lost its rights", after)
				}
				message := meta.FindStatusCondition(seen.Status.Conditions, v1beta1.ConditionReady).Message
				if !strings.Contains(message, "namespace "+workload+": the rights of the syncer end") {
					t.Errorf("the condition says %q", message)
				}
			}
			h.now = began.Add(revokeWait)
			if err := h.reconcile(vc.Name); err != nil {
				t.Fatal(err)
			}
			h.get(ns, "", workload)
			if deleted, retained := !ns.DeletionTimestamp.IsZero(), ns.Labels[names.LabelRetained] == "true"; deleted != (policy == v1beta1.Delete) || retained == deleted {
				t.Errorf("deleted %v, retained %v", deleted, retained)
			}
			if _, kept := ns.Annotations[names.AnnotationSyncerRevoked]; kept && policy == v1beta1.Retain {
				t.Error("the retained namespace keeps the time")
			}
		})
	}
}

func TestDeletionSaysWhatItWaitsFor(t *testing.T) {
	h := newHarness(t)
	vc := cluster("says")
	vc.Spec.DeletionPolicy.PersistentVolumeClaims = v1beta1.Delete
	h.create(vc)
	h.ready(vc.Name)
	workload := names.WorkloadNamespace(vc.Name)
	for _, pod := range []string{"a", "b", "c", "d"} {
		h.mustSlowPod(vc.Name, pod)
	}
	if err := api.Delete(t.Context(), vc); err != nil {
		t.Fatal(err)
	}
	h.mustReconcile(vc.Name)
	h.later()
	message := func() string {
		return meta.FindStatusCondition(h.mustReconcile(vc.Name).Status.Conditions, v1beta1.ConditionReady).Message
	}
	if got, want := message(), "namespace "+workload+": Pods are stopping: a, b, c and more"; !strings.HasSuffix(got, want) {
		t.Errorf("the condition says %q, want %q", got, want)
	}
	for _, pod := range []string{"a", "b"} {
		if err := api.Delete(t.Context(), &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: workload, Name: pod}}, client.GracePeriodSeconds(0)); err != nil {
			t.Fatal(err)
		}
	}
	if got, want := message(), "Pods are stopping: c, d"; !strings.HasSuffix(got, want) {
		t.Errorf("the condition says %q, want %q", got, want)
	}
}

// TestRetainedNamespaceHasNoPods has a Pod that appears just after the first look of the operator at a deleted cluster. The
// namespace is retained when this Pod has stopped too.
func TestRetainedNamespaceHasNoPods(t *testing.T) {
	h := newHarness(t)
	vc := cluster("retained-pods")
	h.create(vc)
	h.ready(vc.Name)
	workload := names.WorkloadNamespace(vc.Name)
	claim := &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{Namespace: workload, Name: "data"}, Spec: corev1.PersistentVolumeClaimSpec{
		AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
		Resources:   corev1.VolumeResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceStorage: resource.MustParse("1Mi")}},
	}}
	if err := api.Create(t.Context(), claim); err != nil {
		t.Fatal(err)
	}
	if err := api.Delete(t.Context(), vc); err != nil {
		t.Fatal(err)
	}
	h.mustReconcile(vc.Name)
	h.mustSlowPod(vc.Name, "last")
	h.later()
	for range 2 {
		h.mustReconcile(vc.Name)
		h.stops(vc.Name, "last")
	}
	ns := &corev1.Namespace{}
	h.get(ns, "", workload)
	if ns.Labels[names.LabelRetained] == "true" {
		t.Error("the namespace is retained while a Pod runs in it")
	}

	// The kubelet removes the Pod when it has stopped.
	if err := api.Delete(t.Context(), &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: workload, Name: "last"}}, client.GracePeriodSeconds(0)); err != nil {
		t.Fatal(err)
	}
	if err := h.reconcile(vc.Name); err != nil {
		t.Fatal(err)
	}
	h.get(ns, "", workload)
	if ns.Labels[names.LabelRetained] != "true" || !ns.DeletionTimestamp.IsZero() {
		t.Errorf("the namespace is not retained: labels %v, deleted %v", ns.Labels, ns.DeletionTimestamp)
	}
	h.get(&corev1.PersistentVolumeClaim{}, workload, "data")
}

// TestPausedClusterIsDeleted has a cluster whose database is not the known one. The pause protects its Pods and volumes from
// that database, and not from the end that the administrator has set.
func TestPausedClusterIsDeleted(t *testing.T) {
	h := newHarness(t)
	vc := cluster("paused-end")
	vc.Spec.Lifetime.MaxAge = "24h"
	h.create(vc)
	h.ready("paused-end")
	state := &corev1.ConfigMap{}
	h.get(state, names.SystemNamespace("paused-end"), names.StateConfigMap)
	state.Data = map[string]string{names.StatePaused: "the virtual database is a different one"}
	if err := api.Update(t.Context(), state); err != nil {
		t.Fatal(err)
	}
	if got := h.mustReconcile("paused-end"); !meta.IsStatusConditionTrue(got.Status.Conditions, v1beta1.ConditionSyncPaused) {
		t.Fatalf("control: the cluster is paused: %+v", got.Status.Conditions)
	}
	h.now = h.now.Add(25 * time.Hour)
	if got := h.mustReconcile("paused-end"); got.DeletionTimestamp.IsZero() {
		t.Error("the cluster outlives its maximum age")
	}
}

func TestQuotaCountsFinishedPods(t *testing.T) {
	h := newHarness(t)
	h.create(cluster("finished"))
	h.ready("finished")
	quota := &corev1.ResourceQuota{}
	h.get(quota, names.WorkloadNamespace("finished"), "budget")
	quota.Status.Hard = quota.Spec.Hard
	quota.Status.Used = quota.Spec.Hard.DeepCopy()
	for name := range quota.Status.Used {
		if name != "count/pods" {
			quota.Status.Used[name] = resource.MustParse("0")
		}
	}
	if err := api.Status().Update(t.Context(), quota); err != nil {
		t.Fatal(err)
	}
	var err error
	for i := range 50 { // The API server learns of the numbers above a moment later.
		if err = h.slowPod(api, "finished", fmt.Sprintf("one-more-%d", i)); err != nil {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	refused(t, "a Pod next to 600 others, most of them finished", "count/pods=600", err)
}
