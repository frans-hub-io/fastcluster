// Copyright The FastCluster Authors.
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"math/rand/v2"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	appsv1 "k8s.io/api/apps/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/fake"
	ctrl "sigs.k8s.io/controller-runtime"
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
	// Clusters that are reconciled at the same time have an API server each, as on a real host.
	var lock sync.Mutex
	virtual := map[string]kubernetes.Interface{}
	h.VirtualClient = func(vc *v1alpha1.VirtualCluster, _ map[string][]byte) (kubernetes.Interface, error) {
		lock.Lock()
		defer lock.Unlock()
		if virtual[vc.Name] == nil {
			virtual[vc.Name] = fake.NewClientset()
		}
		return virtual[vc.Name], nil
	}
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

// restarted is the same operator without its memory. The virtual clusters stay as they are.
func (h *harness) restarted() *harness {
	next := newHarness(h.t)
	next.virtual, next.dynamic, next.VirtualClient = h.virtual, h.dynamic, h.VirtualClient
	next.now, next.Images, next.Settings, next.MaxConcurrentUpdates = h.now, h.Images, h.Settings, h.MaxConcurrentUpdates
	return next
}

// round reconciles all clusters in a random order, four at a time, one queuePeriod after the last round.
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
	dns.Status.ReadyReplicas, dns.Status.AvailableReplicas = 0, 0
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
	dns.Status = appsv1.DeploymentStatus{ObservedGeneration: dns.Generation, Replicas: 3, UpdatedReplicas: 2, ReadyReplicas: 2, AvailableReplicas: 2}
	if err := api.Status().Update(t.Context(), dns); err != nil {
		t.Fatal(err)
	}
	h.mustReconcile("rolling")
	h.want(updateUpdating, "rolling")
}

// notUp has a syncer that never gets ready again, as when a developer takes its rights away in the virtual cluster.
func (h *harness) notUp(name string) {
	h.t.Helper()
	h.controlPlaneUp(name)
	d := &appsv1.Deployment{}
	h.get(d, names.SystemNamespace(name), names.ComponentSyncer)
	d.Status.ReadyReplicas, d.Status.AvailableReplicas = 0, 0
	if err := api.Status().Update(h.t.Context(), d); err != nil {
		h.t.Fatal(err)
	}
}

// rounds reconciles all clusters several times. Those with a new image get ready, except the broken ones.
func (h *harness) rounds(count int, image string, all, broken []string) {
	h.t.Helper()
	for range count {
		h.round(all)
		for _, name := range h.with(image, all) {
			if slices.Contains(broken, name) {
				h.notUp(name)
			} else {
				h.controlPlaneUp(name)
			}
		}
	}
	h.round(all)
}

func (h *harness) metrics() map[string]float64 {
	h.t.Helper()
	registry := prometheus.NewRegistry()
	registry.MustRegister(updateMetrics{h.Reconciler})
	families, err := registry.Gather()
	if err != nil {
		h.t.Fatal(err)
	}
	out := map[string]float64{}
	for _, f := range families {
		out[strings.TrimPrefix(f.GetName(), "fastcluster_updates_")] = f.GetMetric()[0].GetGauge().GetValue()
	}
	return out
}

func (h *harness) stoppedEvents() (out []string) {
	for len(h.events.Events) > 0 {
		if e := <-h.events.Events; strings.Contains(e, " UpdatesStopped ") {
			out = append(out, e)
		}
	}
	return out
}

func (h *harness) message(name string) string {
	h.t.Helper()
	vc := &v1alpha1.VirtualCluster{}
	h.get(vc, "", name)
	return meta.FindStatusCondition(vc.Status.Conditions, v1alpha1.ConditionControlPlaneCurrent).Message
}

// TestCorrectionPassesStalledClusters has as many clusters as the limit that never get ready again, whatever the image.
func TestCorrectionPassesStalledClusters(t *testing.T) {
	all := numbered("ten", 6)
	h := fleet(t, 2, all...)
	broken, others := all[:2], all[2:]
	h.Images.APIServer = "first"
	h.rounds(3, "first", all, broken)
	if m := h.metrics(); !maps.Equal(m, map[string]float64{"running": 2, "stalled": 0, "waiting": 4, "stopped": 0}) {
		t.Errorf("metrics %v", m)
	}
	if e := h.stoppedEvents(); len(e) != 0 || h.message(others[0]) != "" {
		t.Errorf("stopped too early: %q", e)
	}
	h.now = h.now.Add(stallAfter)
	h.rounds(4, "first", all, broken)
	h.now = h.now.Add(7 * day)
	h.rounds(2, "first", all, broken)
	h.want(updateStalled, broken...)
	h.want(updateWaiting, others...)
	if m := h.metrics(); !maps.Equal(m, map[string]float64{"running": 0, "stalled": 2, "waiting": 4, "stopped": 1}) {
		t.Errorf("metrics %v", m)
	}
	if h.message(others[0]) != updatesStopped {
		t.Errorf("message %q", h.message(others[0]))
	}
	if e := h.stoppedEvents(); len(e) != 2 || !strings.Contains(e[0], "2 virtual clusters are stalled") {
		t.Errorf("events %q", e)
	}

	h.Images.APIServer = "second"
	h.rounds(3, "second", all, broken)
	h.want(updateUpdating, broken...)
	h.want(updateWaiting, others...)
	h.now = h.now.Add(stallAfter)
	h.rounds(2, "second", all, broken)
	h = h.restarted() // The condition alone says that these places are free.
	h.rounds(8, "second", all, broken)
	h.want(updateStalled, broken...)
	h.want(updateCurrent, others...)
	if m := h.metrics(); m["stopped"] != 0 || m["stalled"] != 0 {
		t.Errorf("metrics %v", m)
	}
}

// TestEachBadRevisionStopsAtTheLimit has two bad images, one after the other.
func TestEachBadRevisionStopsAtTheLimit(t *testing.T) {
	all := numbered("worse", 6)
	h := fleet(t, 2, all...)
	h.Images.APIServer = "bad"
	h.rounds(3, "bad", all, all)
	h.now = h.now.Add(stallAfter)
	h.rounds(3, "bad", all, all)
	if got := h.with("bad", all); !slices.Equal(got, all[:2]) {
		t.Fatalf("%q have the first image", got)
	}
	h.Images.APIServer = "worse"
	for range 4 {
		h.rounds(3, "worse", all, all)
		h.now = h.now.Add(stallAfter)
	}
	got := h.with("worse", all) // The clock jumps, so the queue does not always go by name.
	if len(got) != 4 || !slices.Equal(got[:2], all[:2]) {
		t.Errorf("%q have the second image, want the two stalled ones and as many as the limit", got)
	}
	for _, name := range all {
		if !slices.Contains(got, name) {
			h.want(updateWaiting, name)
		}
	}
}

func TestAdministratorReleasesAPlace(t *testing.T) {
	all := []string{"free-a", "free-b"}
	h := fleet(t, 1, all...)
	h.Images.APIServer = "new"
	h.rounds(3, "new", all, all[:1])
	annotate := func(value string) {
		t.Helper()
		body := `{"metadata":{"annotations":{"` + names.AnnotationReleasePlace + `":` + value + `}}}`
		if err := api.Patch(t.Context(), cluster("free-a"), client.RawPatch(types.MergePatchType, []byte(body))); err != nil {
			t.Fatal(err)
		}
	}
	annotate(`"true"`)
	h.rounds(3, "new", all, all[:1])
	h.want(updateUpdating, "free-a")
	h.want(updateWaiting, "free-b") // An update that still runs keeps its place.
	annotate(`"no"`)
	h.now = h.now.Add(stallAfter)
	h.rounds(3, "new", all, all[:1])
	h.want(updateStalled, "free-a")
	h.want(updateWaiting, "free-b")
	annotate(`"true"`)
	h.rounds(3, "new", all, all[:1])
	h.want(updateStalled, "free-a")
	h.want(updateCurrent, "free-b")
}

// TestOwnChangeWaitsWhileUpdatesAreStopped must not let a change of a cluster bring the bad revision with it.
func TestOwnChangeWaitsWhileUpdatesAreStopped(t *testing.T) {
	all := []string{"own-a", "own-b", "own-c"}
	h := fleet(t, 1, all...)
	h.Images.APIServer = "bad"
	h.rounds(3, "bad", all, all)
	h.now = h.now.Add(stallAfter)
	h.rounds(2, "bad", all, all)
	h.want(updateStalled, "own-a")
	change := func(name, pool string) {
		t.Helper()
		if err := api.Patch(t.Context(), cluster(name), client.RawPatch(types.MergePatchType, []byte(`{"spec":{"nodeSelector":{"pool":"`+pool+`"}}}`))); err != nil {
			t.Fatal(err)
		}
	}
	change("own-b", "dev")
	h.rounds(3, "bad", all, all)
	h.want(updateWaiting, "own-b")
	if h.image("own-b") == "bad" || h.message("own-b") != updatesStopped+ownChangeWaits {
		t.Errorf("image %q, message %q", h.image("own-b"), h.message("own-b"))
	}
	if h.message("own-c") != updatesStopped {
		t.Errorf("message %q", h.message("own-c"))
	}

	// The restarted operator cannot tell a change of its flags from none before it has seen the cluster.
	h = h.restarted()
	h.mustReconcile("own-b")
	h.want(updateWaiting, "own-b")

	h.create(cluster("own-new"))
	h.mustReconcile("own-new")
	if h.image("own-new") != "bad" {
		t.Error("a new cluster waits")
	}
	h.controlPlaneUp("own-new")
	h.mustReconcile("own-new")
	h.want(updateCurrent, "own-new")
	change("own-new", "dev") // Its revision is the present one already.
	h.mustReconcile("own-new")
	h.want(updateUpdating, "own-new")
	h.controlPlaneUp("own-new")
	h.mustReconcile("own-new")

	h.Images.APIServer = "good"
	h.rounds(6, "good", append(all, "own-new"), nil)
	h.want(updateCurrent, all...)
}

// TestCrashAfterReadyIsNotCurrent has an image whose Pods get ready and then crash.
func TestCrashAfterReadyIsNotCurrent(t *testing.T) {
	all := []string{"crashing-a", "crashing-b"}
	h := fleet(t, 1, all...)
	h.Images.APIServer = "new"
	h.round(all)
	h.round(all)
	h.controlPlaneUp("crashing-a")
	sts := &appsv1.StatefulSet{}
	h.get(sts, names.SystemNamespace("crashing-a"), names.ComponentAPIServer)
	sts.Status.AvailableReplicas = 0
	if err := api.Status().Update(t.Context(), sts); err != nil {
		t.Fatal(err)
	}
	h.round(all)
	h.want(updateUpdating, "crashing-a")
	h.want(updateWaiting, "crashing-b")
	h.now = h.now.Add(stallAfter)
	h.round(all)
	h.want(updateStalled, "crashing-a")

	// Its Pods look ready at the next revision, but it was stalled, so it frees its place all the same.
	h.Images.APIServer = "next"
	crash := func() {
		t.Helper()
		h.controlPlaneUp("crashing-a")
		h.get(sts, names.SystemNamespace("crashing-a"), names.ComponentAPIServer)
		sts.Status.AvailableReplicas = 0
		if err := api.Status().Update(t.Context(), sts); err != nil {
			t.Fatal(err)
		}
	}
	h.round(all)
	crash()
	h.now = h.now.Add(stallAfter)
	h.round(all)
	h.round(all)
	h.want(updateStalled, "crashing-a")
	h.want(updateUpdating, "crashing-b")

	for _, name := range []string{names.ComponentControllerManager, names.ComponentSyncer, names.ComponentDNS} {
		d := &appsv1.Deployment{}
		h.get(d, sts.Namespace, name)
		if d.Spec.MinReadySeconds < 10 {
			t.Errorf("%s: minReadySeconds %d", name, d.Spec.MinReadySeconds)
		}
		// A control plane of an earlier release has none.
		d.Spec.MinReadySeconds = 0
		if err := api.Update(t.Context(), d); err != nil {
			t.Fatal(err)
		}
		h.mustReconcile("crashing-a")
		if h.get(d, sts.Namespace, name); d.Spec.MinReadySeconds < 10 {
			t.Errorf("%s: minReadySeconds did not come back", name)
		}
	}
	if sts.Spec.MinReadySeconds < 10 {
		t.Errorf("API server: minReadySeconds %d", sts.Spec.MinReadySeconds)
	}
}

func TestWaitingClustersAskLessOften(t *testing.T) {
	all := numbered("poll", 5)
	h := fleet(t, 1, all...)
	h.Images.APIServer = "bad"
	h.round(all)
	h.round(all)
	h.round(all)
	after := func(name string) time.Duration {
		t.Helper()
		result, err := h.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKey{Name: name}})
		if err != nil {
			t.Fatal(err)
		}
		return result.RequeueAfter
	}
	if first, last := after(all[1]), after(all[4]); first != queuePeriod || last != backPeriod {
		t.Errorf("the first one asks after %s, the last one after %s", first, last)
	}
	h.now = h.now.Add(stallAfter)
	h.round(all)
	h.round(all)
	for _, name := range all[1:] {
		if got := after(name); got != resyncPeriod {
			t.Errorf("%s asks after %s while updates are stopped", name, got)
		}
	}
	h.writes.Store(0)
	h.round(all)
	if n := h.writes.Load(); n != 0 {
		t.Errorf("%d writes while updates are stopped", n)
	}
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

// TestStoppedUpdatesAreReportedWithoutAQueue has as many stalled clusters as the limit, and nobody waits.
func TestStoppedUpdatesAreReportedWithoutAQueue(t *testing.T) {
	all := []string{"quiet-a", "quiet-b"}
	h := fleet(t, 2, all...)
	h.stoppedEvents()
	h.Images.APIServer = "new"
	h.rounds(3, "new", all, all)
	if e := h.stoppedEvents(); len(e) != 0 {
		t.Errorf("reported too early: %q", e)
	}
	h.now = h.now.Add(stallAfter)
	h.rounds(3, "new", all, all)
	h.want(updateStalled, all...)
	if e := h.stoppedEvents(); len(e) != 1 || !strings.Contains(e[0], "2 virtual clusters are stalled") {
		t.Errorf("events %q", e)
	}
	h.now = h.now.Add(stoppedPeriod)
	h.rounds(2, "new", all, all)
	if e := h.stoppedEvents(); len(e) != 1 {
		t.Errorf("events after a while %q", e)
	}
}
