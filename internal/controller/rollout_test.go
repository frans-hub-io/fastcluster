// Copyright The FastCluster Authors.
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/frans-hub-io/fastcluster/api/v1alpha1"
	"github.com/frans-hub-io/fastcluster/internal/names"
)

// fleet returns ready clusters that are the only ones on the host.
func fleet(t *testing.T, limit int, clusters ...string) *harness {
	t.Helper()
	all := &v1alpha1.VirtualClusterList{}
	if err := api.List(t.Context(), all); err != nil {
		t.Fatal(err)
	}
	for i := range all.Items {
		// Those with a finalizer stay, but a cluster that is being deleted does not count.
		if err := client.IgnoreNotFound(api.Delete(t.Context(), &all.Items[i])); err != nil {
			t.Fatal(err)
		}
	}
	h := newHarness(t)
	h.MaxConcurrentUpdates = limit
	for _, name := range clusters {
		h.create(cluster(name))
		h.ready(name)
	}
	return h
}

func numbered(prefix string, count int) []string {
	var out []string
	for i := range count {
		out = append(out, fmt.Sprintf("%s-%02d", prefix, i))
	}
	return out
}

// restarted is the same operator without its memory.
func (h *harness) restarted() *harness {
	next := newHarness(h.t)
	next.now, next.Images, next.Settings, next.MaxConcurrentUpdates = h.now, h.Images, h.Settings, h.MaxConcurrentUpdates
	return next
}

// round reconciles all clusters in a random order, four at a time, five seconds after the last round.
func (h *harness) round(clusters []string) {
	h.t.Helper()
	h.now = h.now.Add(queuePeriod)
	var workers sync.WaitGroup
	next := make(chan string)
	for range 4 {
		workers.Go(func() {
			for name := range next {
				if err := h.reconcile(name); err != nil {
					h.t.Errorf("%s: %v", name, err)
				}
			}
		})
	}
	for _, i := range rand.Perm(len(clusters)) {
		next <- clusters[i]
	}
	close(next)
	workers.Wait()
}

func (h *harness) image(name string) string {
	h.t.Helper()
	sts := &appsv1.StatefulSet{}
	h.get(sts, names.SystemNamespace(name), names.ComponentAPIServer)
	return sts.Spec.Template.Spec.Containers[0].Image
}

func (h *harness) with(image string, clusters []string) (out []string) {
	h.t.Helper()
	for _, name := range clusters {
		if h.image(name) == image {
			out = append(out, name)
		}
	}
	return out
}

func (h *harness) reason(name string) string {
	h.t.Helper()
	vc := &v1alpha1.VirtualCluster{}
	h.get(vc, "", name)
	c := meta.FindStatusCondition(vc.Status.Conditions, v1alpha1.ConditionControlPlaneCurrent)
	if c == nil {
		return ""
	}
	if (c.Reason == updateCurrent) != (c.Status == "True") {
		h.t.Errorf("%s: %+v", name, c)
	}
	return c.Reason
}

func (h *harness) want(reason string, clusters ...string) {
	h.t.Helper()
	for _, name := range clusters {
		if got := h.reason(name); got != reason {
			h.t.Errorf("%s is %q, want %q", name, got, reason)
		}
	}
}

func TestUpdatesKeepTheLimit(t *testing.T) {
	const limit = 3
	all := numbered("many", 12)
	h := fleet(t, limit, all...)
	h.want(updateCurrent, all...)
	h.Images.APIServer = "new"
	var order []string
	ready := map[string]bool{}
	for i := 0; len(ready) < len(all); i++ {
		if i > 60 {
			t.Fatalf("only %d clusters are current", len(ready))
		}
		if i == 5 {
			h = h.restarted()
		}
		h.round(all)
		var busy []string
		for _, name := range h.with("new", all) {
			if !slices.Contains(order, name) {
				order = append(order, name)
			}
			if !ready[name] {
				busy = append(busy, name)
			}
		}
		if len(busy) > limit {
			t.Fatalf("round %d: %q are in an update", i, busy)
		}
		if i%2 == 1 && len(busy) > 0 {
			h.controlPlaneUp(busy[0])
			ready[busy[0]] = true
		}
	}
	h.round(all)
	h.want(updateCurrent, all...)
	if len(order) != len(all) || !slices.IsSortedFunc(order, func(a, b string) int {
		if d := slices.Index(all, a) - slices.Index(all, b); d <= -limit || d >= limit {
			return d
		}
		return 0
	}) {
		t.Errorf("order %q", order)
	}
	h.writes.Store(0)
	h.round(all)
	if n := h.writes.Load(); n != 0 {
		t.Errorf("%d writes on settled clusters", n)
	}
}

func TestBadImageStopsAtTheLimit(t *testing.T) {
	all := numbered("bad", 5)
	h := fleet(t, 2, all...)
	h.Images.APIServer = "broken"
	for range 4 {
		h.round(all)
	}
	h.want(updateUpdating, all[:2]...)
	h.now = h.now.Add(stallAfter)
	for i := range 6 {
		if i == 3 {
			h = h.restarted()
		}
		h.round(all)
	}
	h.want(updateStalled, all[:2]...)
	h.want(updateWaiting, all[2:]...)
	if got := h.with("broken", all); !slices.Equal(got, all[:2]) {
		t.Fatalf("%q have the broken image", got)
	}

	// The stalled clusters hold the places, so the correction must reach them first.
	h.Images.APIServer = "fixed"
	h.round(all)
	h.want(updateUpdating, all[:2]...)
	if got := h.with("fixed", all); !slices.Equal(got, all[:2]) {
		t.Fatalf("%q have the corrected image", got)
	}
	for range 8 {
		for _, name := range h.with("fixed", all) {
			h.controlPlaneUp(name)
		}
		h.round(all)
	}
	h.want(updateCurrent, all...)
	if got := h.with("fixed", all); len(got) != len(all) {
		t.Errorf("only %q have the corrected image", got)
	}
}

func TestStalledClusterBecomesCurrent(t *testing.T) {
	h := fleet(t, 1, "late")
	h.Images.APIServer = "new"
	h.round([]string{"late"})
	h.round([]string{"late"})
	h.now = h.now.Add(stallAfter - time.Second)
	h.mustReconcile("late")
	h.want(updateUpdating, "late")
	h.now = h.now.Add(time.Second)
	h.mustReconcile("late")
	h.want(updateStalled, "late")
	h.controlPlaneUp("late")
	h.mustReconcile("late")
	h.want(updateCurrent, "late")
}

func TestWaitingClusterIsRevertedWithoutAnUpdate(t *testing.T) {
	all := []string{"revert-a", "revert-b"}
	h := fleet(t, 1, all...)
	old := h.Images.APIServer
	h.Images.APIServer = "broken"
	h.round(all)
	h.round(all)
	h.want(updateWaiting, "revert-b")
	h.Images.APIServer = old
	h.round(all)
	h.want(updateUpdating, "revert-a")
	h.want(updateCurrent, "revert-b")
}

// TestTimeInTheQueueIsNotTimeOfTheUpdate guards the ten minutes: both reasons have the same condition status.
func TestTimeInTheQueueIsNotTimeOfTheUpdate(t *testing.T) {
	all := []string{"queue-a", "queue-b"}
	h := fleet(t, 1, all...)
	h.Images.APIServer = "new"
	h.round(all)
	h.round(all)
	h.now = h.now.Add(3 * stallAfter)
	h.round(all)
	h.want(updateStalled, "queue-a")
	h.controlPlaneUp("queue-a")
	h.mustReconcile("queue-a")
	h.mustReconcile("queue-b")
	h = h.restarted()
	h.mustReconcile("queue-b")
	h.want(updateUpdating, "queue-b")
}

func TestSpecChangeIsNotDelayed(t *testing.T) {
	all := []string{"spec-a", "spec-b", "spec-c"}
	h := fleet(t, 1, all...)
	h.Images.APIServer = "new"
	h.round(all)
	h.round(all)
	h.want(updateUpdating, "spec-a")
	patch := func(name, spec string) {
		t.Helper()
		if err := api.Patch(t.Context(), cluster(name), client.RawPatch(types.MergePatchType, []byte(`{"spec":`+spec+`}`))); err != nil {
			t.Fatal(err)
		}
		h.mustReconcile(name)
	}
	patch("spec-c", `{"owner":{"name":"ben@example.com"},"budget":{"pods":7}}`)
	h.want(updateWaiting, "spec-c")
	if got := h.with("new", all); !slices.Equal(got, all[:1]) {
		t.Errorf("a change that no workload sees started an update: %q", got)
	}
	patch("spec-c", `{"nodeSelector":{"pool":"dev"}}`)
	h.want(updateUpdating, "spec-c")
	syncer := &appsv1.Deployment{}
	h.get(syncer, names.SystemNamespace("spec-c"), names.ComponentSyncer)
	if !slices.Contains(syncer.Spec.Template.Spec.Containers[0].Command, `--node-selector={"pool":"dev"}`) {
		t.Error("the change waits")
	}

	// It takes a place: one is still held after the first cluster is done.
	h.controlPlaneUp("spec-a")
	h.round(all)
	h.want(updateCurrent, "spec-a")
	h.want(updateWaiting, "spec-b")
	h.controlPlaneUp("spec-c")
	h.mustReconcile("spec-c")
	h.mustReconcile("spec-b")
	h.want(updateUpdating, "spec-b")
}

func TestNewClusterDoesNotWait(t *testing.T) {
	all := []string{"old-a", "old-b"}
	h := fleet(t, 1, all...)
	h.Images.APIServer = "broken"
	h.round(all)
	h.round(all)
	h.create(cluster("a-new"))
	h.mustReconcile("a-new")
	if h.image("a-new") != "broken" {
		t.Error("the new cluster waits")
	}
	h.want("", "a-new")
	// It has never been ready, so a correction reaches it at once too.
	h.Images.APIServer = "fixed"
	h.mustReconcile("a-new")
	if h.image("a-new") != "fixed" {
		t.Error("the correction waits")
	}
	h.controlPlaneUp("a-new")
	h.mustReconcile("a-new")
	h.want(updateCurrent, "a-new")
	h.round(all)
	h.want(updateUpdating, "old-a")
	h.want(updateWaiting, "old-b")
}

func TestLostWorkloadsAreRestored(t *testing.T) {
	all := []string{"lost-a", "lost-b", "lost-c"}
	h := fleet(t, 1, all...)
	h.Images.APIServer = "new"
	h.round(all)
	h.round(all)
	h.want(updateWaiting, "lost-b", "lost-c")
	remove := func(obj client.Object, cluster, name string) {
		t.Helper()
		obj.SetNamespace(names.SystemNamespace(cluster))
		obj.SetName(name)
		if err := api.Delete(t.Context(), obj, client.PropagationPolicy("Background")); err != nil {
			t.Fatal(err)
		}
	}
	remove(&appsv1.Deployment{}, "lost-b", names.ComponentDNS)
	h.mustReconcile("lost-b")
	h.get(&appsv1.Deployment{}, names.SystemNamespace("lost-b"), names.ComponentDNS)
	if h.image("lost-b") == "new" {
		t.Error("the repair of one workload updated the others")
	}
	h.want(updateWaiting, "lost-b")
	remove(&appsv1.StatefulSet{}, "lost-c", names.ComponentAPIServer)
	h.mustReconcile("lost-c")
	if h.image("lost-c") != "new" {
		t.Error("no API server")
	}
	h.want("", "lost-c")
}

// TestCrashBetweenStatusAndTemplate stops the operator after it has taken a place and before it has written a workload.
func TestCrashBetweenStatusAndTemplate(t *testing.T) {
	all := []string{"crash-a", "crash-b"}
	h := fleet(t, 1, all...)
	h.Images.APIServer = "new"
	h.round(all)
	h.Client = interceptor.NewClient(asOperator, interceptor.Funcs{Update: func(ctx context.Context, c client.WithWatch, o client.Object, opts ...client.UpdateOption) error {
		if _, ok := o.(*appsv1.StatefulSet); ok {
			return errors.New("crash")
		}
		return c.Update(ctx, o, opts...)
	}})
	if err := h.reconcile("crash-a"); err == nil || !strings.Contains(err.Error(), "crash") {
		t.Fatal(err)
	}
	h = h.restarted()
	h.want(updateUpdating, "crash-a")
	h.now = h.now.Add(queuePeriod)
	h.mustReconcile("crash-b")
	h.now = h.now.Add(queuePeriod)
	h.mustReconcile("crash-b")
	h.want(updateWaiting, "crash-b")
	h.mustReconcile("crash-a")
	if got := h.with("new", all); !slices.Equal(got, all[:1]) {
		t.Errorf("%q have the new image", got)
	}
}

func TestDeletedClusterGivesItsPlaceBack(t *testing.T) {
	all := []string{"gone-a", "gone-b"}
	h := fleet(t, 1, all...)
	h.Images.APIServer = "new"
	h.round(all)
	h.round(all)
	h.want(updateUpdating, "gone-a")
	h.want(updateWaiting, "gone-b")
	if err := api.Delete(t.Context(), cluster("gone-a")); err != nil {
		t.Fatal(err)
	}
	h.mustReconcile("gone-b")
	h.want(updateUpdating, "gone-b")
}

func TestBrokenClusterDoesNotStopTheOthers(t *testing.T) {
	all := []string{"sick-a", "sick-b"}
	h := fleet(t, 1, all...)
	dns := &appsv1.Deployment{}
	h.get(dns, names.SystemNamespace("sick-a"), names.ComponentDNS)
	dns.Status.ReadyReplicas = 0
	if err := api.Status().Update(t.Context(), dns); err != nil {
		t.Fatal(err)
	}
	h.Images.APIServer = "new"
	h.round(all)
	h.round(all)
	h.want(updateUpdating, "sick-a")
	h.want(updateWaiting, "sick-b")
	h.now = h.now.Add(stallAfter)
	h.mustReconcile("sick-a")
	h = h.restarted()
	h.round(all)
	h.round(all)
	h.want(updateStalled, "sick-a")
	h.want(updateUpdating, "sick-b")
}

// TestOldReplicasDoNotEndAnUpdate has a Deployment that keeps its old Pods while the new ones do not start.
func TestOldReplicasDoNotEndAnUpdate(t *testing.T) {
	h := fleet(t, 1, "rolling")
	h.Images.DNS = "broken"
	h.round([]string{"rolling"})
	h.round([]string{"rolling"})
	h.controlPlaneUp("rolling")
	dns := &appsv1.Deployment{}
	h.get(dns, names.SystemNamespace("rolling"), names.ComponentDNS)
	dns.Status = appsv1.DeploymentStatus{ObservedGeneration: dns.Generation, Replicas: 3, UpdatedReplicas: 2, ReadyReplicas: 2}
	if err := api.Status().Update(t.Context(), dns); err != nil {
		t.Fatal(err)
	}
	h.mustReconcile("rolling")
	h.want(updateUpdating, "rolling")
}

func TestOwnChange(t *testing.T) {
	const old = "3/spec/addresses"
	for after, want := range map[string]bool{
		old:                  false,
		"4/spec/addresses":   false,
		"3/other/addresses":  false, // A new release has added a default.
		"4/other/addresses":  true,
		"3/spec/new-address": true,
	} {
		if got := ownChange(old, after); got != want {
			t.Errorf("%s: %v", after, got)
		}
	}
	if ownChange("", old) {
		t.Error("a control plane without a record counts as changed")
	}
}

// TestTemplateFields makes everybody who adds a field to the spec decide whether it reaches the workloads.
func TestTemplateFields(t *testing.T) {
	ignored := []string{"Owner", "Team", "Budget", "Isolation", "Egress", "Lifetime", "DeletionPolicy"}
	full := v1alpha1.VirtualClusterSpec{
		KubernetesVersion: "x", StorageClasses: []v1alpha1.StorageClass{{}}, NodeSelector: map[string]v1alpha1.LabelValue{"a": "b"},
		ControlPlane: v1alpha1.ControlPlane{Storage: &v1alpha1.ControlPlaneStorage{}}, Access: v1alpha1.Access{Hostname: "x"},
		DNS: v1alpha1.DNS{Upstreams: []string{"x"}}, Egress: v1alpha1.Egress{Internet: new(true)}, Routing: v1alpha1.Routing{Gateway: "x"},
	}
	kept := reflect.ValueOf(templateFields(full))
	for i := range kept.NumField() {
		if name := kept.Type().Field(i).Name; kept.Field(i).IsZero() != slices.Contains(ignored, name) {
			t.Errorf("spec.%s: decide in templateFields", name)
		}
	}
}
