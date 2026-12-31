// Copyright The FastCluster Authors.
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/frans-hub-io/fastcluster/api/v1alpha1"
	"github.com/frans-hub-io/fastcluster/internal/names"
)

var errCrash = errors.New("crash")

// crashing is an operator whose process ends after a number of writes. left is what remains of them.
func crashing(t *testing.T, writes int) (h *harness, left *int) {
	h = newHarness(t)
	write := func() error {
		if writes == 0 {
			return errCrash
		}
		writes--
		return nil
	}
	h.Client = interceptor.NewClient(asOperator, interceptor.Funcs{
		Create: func(ctx context.Context, c client.WithWatch, o client.Object, opts ...client.CreateOption) error {
			if err := write(); err != nil {
				return err
			}
			return c.Create(ctx, o, opts...)
		},
		Update: func(ctx context.Context, c client.WithWatch, o client.Object, opts ...client.UpdateOption) error {
			if err := write(); err != nil {
				return err
			}
			return c.Update(ctx, o, opts...)
		},
		Patch: func(ctx context.Context, c client.WithWatch, o client.Object, p client.Patch, opts ...client.PatchOption) error {
			if err := write(); err != nil {
				return err
			}
			return c.Patch(ctx, o, p, opts...)
		},
		SubResourcePatch: func(ctx context.Context, c client.Client, sub string, o client.Object, p client.Patch, opts ...client.SubResourcePatchOption) error {
			if err := write(); err != nil {
				return err
			}
			return c.SubResource(sub).Patch(ctx, o, p, opts...)
		},
		Delete: func(ctx context.Context, c client.WithWatch, o client.Object, opts ...client.DeleteOption) error {
			if err := write(); err != nil {
				return err
			}
			return c.Delete(ctx, o, opts...)
		},
		DeleteAllOf: func(ctx context.Context, c client.WithWatch, o client.Object, opts ...client.DeleteAllOfOption) error {
			if err := write(); err != nil {
				return err
			}
			return c.DeleteAllOf(ctx, o, opts...)
		},
	})
	return h, &writes
}

// TestOperatorCrashAfterEveryWrite creates and deletes a cluster while the process ends after the n-th write, for every n.
func TestOperatorCrashAfterEveryWrite(t *testing.T) {
	for _, policy := range []v1alpha1.RetentionPolicy{v1alpha1.Delete, v1alpha1.Retain} {
		t.Run(string(policy), func(t *testing.T) { crashEverywhere(t, policy) })
	}
}

func crashEverywhere(t *testing.T, policy v1alpha1.RetentionPolicy) {
	const enough = 200
	for n, finished := 0, false; !finished; n++ {
		if n == enough {
			t.Fatal("the scenario never ends")
		}
		name := fmt.Sprintf("crash-%s-%d", strings.ToLower(string(policy)), n)
		workload := names.WorkloadNamespace(name)
		vc := cluster(name)
		vc.Spec.DeletionPolicy.PersistentVolumeClaims = policy
		newHarness(t).create(vc)
		first, left := crashing(t, n)
		err := first.reconcile(name)
		if err != nil && !errors.Is(err, errCrash) {
			t.Fatalf("write %d: %v", n, err)
		}
		created := err == nil && *left > 0

		second := newHarness(t)
		second.ready(name)
		second.settled(name)
		if err := second.slowPod(api, name, "app"); err != nil {
			t.Fatalf("write %d: %v", n, err)
		}
		if policy == v1alpha1.Retain {
			claim := &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{Namespace: workload, Name: "data"}, Spec: corev1.PersistentVolumeClaimSpec{
				AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
				Resources:   corev1.VolumeResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceStorage: resource.MustParse("1Mi")}},
			}}
			if err := api.Create(t.Context(), claim); err != nil {
				t.Fatal(err)
			}
		}

		if err := api.Delete(t.Context(), vc); err != nil {
			t.Fatal(err)
		}
		app := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: workload, Name: "app"}}
		// The kubelet removes the Pod when it has stopped.
		kubelet := func(h *harness) bool {
			err := api.Get(t.Context(), client.ObjectKeyFromObject(app), app)
			if err == nil && !app.DeletionTimestamp.IsZero() {
				h.stops(name, "app")
				err = api.Delete(t.Context(), app, client.GracePeriodSeconds(0))
			}
			if client.IgnoreNotFound(err) != nil {
				t.Fatal(err)
			}
			return apierrors.IsNotFound(err)
		}
		done := func(namespace string) bool {
			ns := &corev1.Namespace{}
			second.get(ns, "", namespace)
			if policy == v1alpha1.Retain {
				return ns.DeletionTimestamp.IsZero() && ns.Labels[names.LabelRetained] == "true"
			}
			return !ns.DeletionTimestamp.IsZero()
		}
		look := func(h *harness) error {
			if done(workload) && done(names.SystemNamespace(name)) {
				return nil // The namespaces wait for their controller, or the cluster is gone.
			}
			err := h.reconcile(name)
			h.later()
			kubelet(h)
			return err
		}
		third, left := crashing(t, n)
		for range 5 {
			if err = look(third); err != nil {
				break
			}
		}
		if err != nil && !errors.Is(err, errCrash) {
			t.Fatalf("deletion, write %d: %v", n, err)
		}
		finished = created && err == nil && *left > 0
		fourth := newHarness(t)
		fourth.now = third.now
		for range 5 {
			if err := look(fourth); err != nil {
				t.Fatalf("after write %d: %v", n, err)
			}
		}
		for _, namespace := range []string{workload, names.SystemNamespace(name)} {
			if !done(namespace) {
				t.Errorf("write %d: %s is not finished", n, namespace)
			}
		}
		if !kubelet(fourth) {
			t.Errorf("write %d: the Pod is not stopped", n)
		}
		if policy == v1alpha1.Retain {
			if err := fourth.reconcile(name); err != nil {
				t.Fatal(err)
			}
			if err := api.Get(t.Context(), client.ObjectKeyFromObject(vc), vc); !apierrors.IsNotFound(err) {
				t.Errorf("write %d: the cluster is still there: %v", n, err)
			}
			fourth.get(&corev1.PersistentVolumeClaim{}, workload, "data")
			fourth.get(&corev1.PersistentVolumeClaim{}, names.SystemNamespace(name), names.StatePVC)
		}
	}
}

// TestChangesWhileTheOperatorIsAway changes clusters and what the operator made for them, and then starts a new operator.
func TestChangesWhileTheOperatorIsAway(t *testing.T) {
	h := newHarness(t)
	for _, name := range []string{"away-changed", "away-deleted"} {
		h.create(cluster(name))
		h.ready(name)
	}
	system, workload := names.SystemNamespace("away-changed"), names.WorkloadNamespace("away-changed")
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	volume := &corev1.PersistentVolumeClaim{}
	h.get(volume, system, names.StatePVC)
	secret := &corev1.Secret{}
	h.get(secret, system, names.PKISecret)

	vc := &v1alpha1.VirtualCluster{}
	h.get(vc, "", "away-changed")
	vc.Spec.Budget.Pods, vc.Spec.Budget.CPU = 7, resource.MustParse("3")
	must(api.Update(t.Context(), vc))
	h.setEgress("away-changed", `{"internet":false}`)
	must(api.Delete(t.Context(), &networkingv1.NetworkPolicy{ObjectMeta: metav1.ObjectMeta{Namespace: workload, Name: "workload"}}))
	must(api.Delete(t.Context(), &corev1.ResourceQuota{ObjectMeta: metav1.ObjectMeta{Namespace: workload, Name: "budget"}}))
	must(api.Delete(t.Context(), &appsv1.StatefulSet{ObjectMeta: metav1.ObjectMeta{Namespace: system, Name: names.ComponentAPIServer}}))
	must(api.DeleteAllOf(t.Context(), &rbacv1.RoleBinding{}, client.InNamespace(workload)))
	must(api.Delete(t.Context(), cluster("away-deleted")))
	h.create(cluster("away-new"))

	next := h.restarted()
	next.ready("away-changed")
	next.settled("away-changed")
	quota := &corev1.ResourceQuota{}
	next.get(quota, workload, "budget")
	if pods, cpu := quota.Spec.Hard[corev1.ResourcePods], quota.Spec.Hard[corev1.ResourceLimitsCPU]; pods.Value() != 7 || cpu.Value() != 3 {
		t.Errorf("quota %v", quota.Spec.Hard)
	}
	next.get(&networkingv1.NetworkPolicy{}, workload, "workload")
	egress := &networkingv1.NetworkPolicy{}
	next.get(egress, workload, names.EgressPolicy)
	for _, rule := range egress.Spec.Egress {
		for _, peer := range rule.To {
			if peer.IPBlock != nil {
				t.Errorf("the internet is open: %v", peer.IPBlock)
			}
		}
	}
	for _, kept := range []client.Object{volume, secret} {
		uid := kept.GetUID()
		if next.get(kept, system, kept.GetName()); kept.GetUID() != uid {
			t.Errorf("%T was replaced", kept)
		}
	}
	next.mustReconcile("away-deleted")
	next.later()
	next.mustReconcile("away-deleted")
	ns := &corev1.Namespace{}
	if next.get(ns, "", names.WorkloadNamespace("away-deleted")); ns.DeletionTimestamp.IsZero() {
		t.Error("the deleted cluster is still there")
	}
	next.ready("away-new")
}

// TestVirtualAPIAwayForTheOperator: a virtual API server that does not answer is a matter of its own cluster.
func TestVirtualAPIAwayForTheOperator(t *testing.T) {
	h := newHarness(t)
	h.create(cluster("silent"))
	h.create(cluster("fine"))
	h.ready("silent")
	connect := h.VirtualClient
	h.VirtualClient = func(vc *v1alpha1.VirtualCluster, root map[string][]byte) (kubernetes.Interface, error) {
		if vc.Name == "silent" {
			return nil, apierrors.NewTimeoutError("no answer", 1)
		}
		return connect(vc, root)
	}
	if err := h.reconcile("silent"); err == nil {
		t.Error("the operator does not try again")
	}
	h.setEgress("silent", `{"internet":false}`)
	_ = h.reconcile("silent")
	egress := &networkingv1.NetworkPolicy{}
	h.get(egress, names.WorkloadNamespace("silent"), names.EgressPolicy)
	if len(egress.Spec.Egress) > 0 && len(egress.Spec.Egress[0].To) > 0 && egress.Spec.Egress[0].To[0].IPBlock != nil {
		t.Errorf("the change of spec.egress waits for the virtual API server: %+v", egress.Spec.Egress)
	}
	vc := &v1alpha1.VirtualCluster{}
	h.get(vc, "", "silent")
	if !vc.DeletionTimestamp.IsZero() || vc.Status.Phase == v1alpha1.PhaseBlocked {
		t.Errorf("status %+v", vc.Status)
	}
	h.ready("fine")
	h.VirtualClient = connect
	h.ready("silent")
	if err := api.Delete(t.Context(), vc); err != nil {
		t.Fatal(err)
	}
	h.VirtualClient = func(*v1alpha1.VirtualCluster, map[string][]byte) (kubernetes.Interface, error) {
		t.Error("the deletion asks the virtual API server")
		return nil, errCrash
	}
	h.mustReconcile("silent")
}
