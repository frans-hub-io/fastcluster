// Copyright The FastCluster Authors.
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	coordinationv1 "k8s.io/api/coordination/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/frans-hub-io/fastcluster/api/v1alpha1"
	"github.com/frans-hub-io/fastcluster/internal/names"
)

const day = 24 * time.Hour

// aging is a cluster in a test that moves the clock.
type aging struct {
	*harness
	name    string
	created time.Time
}

func newAging(t *testing.T, name, idleTimeout, maxAge string) *aging {
	h := newHarness(t)
	vc := cluster(name)
	vc.Spec.Lifetime = v1alpha1.Lifetime{IdleTimeout: v1alpha1.Period(idleTimeout), MaxAge: v1alpha1.Period(maxAge)}
	h.create(vc)
	return &aging{harness: h, name: name, created: vc.CreationTimestamp.Time}
}

// at reconciles at a time after the creation.
func (a *aging) at(age time.Duration) *v1alpha1.VirtualCluster {
	a.t.Helper()
	a.now = a.created.Add(age)
	return a.mustReconcile(a.name)
}

func (a *aging) alive(age time.Duration) *v1alpha1.VirtualCluster {
	a.t.Helper()
	vc := a.at(age)
	if vc.Name == "" || !vc.DeletionTimestamp.IsZero() {
		a.t.Fatalf("deleted at the age of %s", age)
	}
	return vc
}

func (a *aging) deleted(age time.Duration) {
	a.t.Helper()
	if vc := a.at(age); vc.Name != "" && vc.DeletionTimestamp.IsZero() {
		a.t.Fatalf("not deleted at the age of %s: %+v", age, vc.Status)
	}
}

func (a *aging) annotate(value string) {
	a.t.Helper()
	vc := &v1alpha1.VirtualCluster{}
	a.get(vc, "", a.name)
	before := vc.DeepCopy()
	metav1.SetMetaDataAnnotation(&vc.ObjectMeta, names.AnnotationLastActivity, value)
	if value == "" {
		delete(vc.Annotations, names.AnnotationLastActivity)
	}
	if err := api.Patch(a.t.Context(), vc, client.MergeFrom(before)); err != nil {
		a.t.Fatal(err)
	}
}

func (a *aging) stamp(age time.Duration) string { return a.created.Add(age).UTC().Format(time.RFC3339) }

// lease gives the cluster a console whose Lease was acquired and renewed at these ages.
func (a *aging) lease(acquired, renewed time.Duration) {
	a.t.Helper()
	a.ConsoleLease = "fastcluster-console"
	lease := &coordinationv1.Lease{ObjectMeta: metav1.ObjectMeta{Namespace: operatorNamespace, Name: a.ConsoleLease}}
	a.t.Cleanup(func() { _ = api.Delete(context.Background(), lease) })
	err := api.Get(a.t.Context(), client.ObjectKeyFromObject(lease), lease)
	lease.Spec.AcquireTime, lease.Spec.RenewTime = new(metav1.NewMicroTime(a.created.Add(acquired))), new(metav1.NewMicroTime(a.created.Add(renewed)))
	if apierrors.IsNotFound(err) {
		err = api.Create(a.t.Context(), lease)
	} else if err == nil {
		err = api.Update(a.t.Context(), lease)
	}
	if err != nil {
		a.t.Fatal(err)
	}
}

func (a *aging) heard(reason string) (count int) {
	for {
		select {
		case e := <-a.events.Events:
			if strings.Contains(e, " "+reason+" ") {
				count++
			}
		default:
			return count
		}
	}
}

func (a *aging) wantEnd(vc *v1alpha1.VirtualCluster, reason v1alpha1.ExpiryReason, age time.Duration) {
	a.t.Helper()
	if s := vc.Status; s.ExpiresAt == nil || !s.ExpiresAt.Time.Equal(a.created.Add(age)) || s.ExpiryReason != reason {
		a.t.Errorf("end %v for %q, want %s for %q", s.ExpiresAt, s.ExpiryReason, a.created.Add(age), reason)
	}
}

func TestNoLifetime(t *testing.T) {
	a := newAging(t, "forever", "", "")
	vc := a.alive(9000 * day)
	if s := vc.Status; s.ExpiresAt != nil || s.ExpiryReason != "" || s.LastActivity == nil || meta.FindStatusCondition(s.Conditions, v1alpha1.ConditionExpiring) != nil {
		t.Errorf("%+v", s)
	}
}

func TestMaxAge(t *testing.T) {
	a := newAging(t, "max-age", "", "9d")
	vc := a.alive(2*day - time.Second)
	a.wantEnd(vc, v1alpha1.ExpiryMaxAge, 9*day)
	if meta.FindStatusCondition(vc.Status.Conditions, v1alpha1.ConditionExpiring) != nil || a.heard("Expiring") != 0 {
		t.Error("the condition Expiring is there more than 7 days before the end")
	}
	c := meta.FindStatusCondition(a.alive(2*day).Status.Conditions, v1alpha1.ConditionExpiring)
	if c == nil || c.Status != metav1.ConditionTrue || c.Reason != "MaxAge" || a.heard("Expiring") != 1 {
		t.Errorf("condition %+v", c)
	}
	a.annotate(a.stamp(3 * day)) // Activity does not move this end.
	a.wantEnd(a.alive(4*day), v1alpha1.ExpiryMaxAge, 9*day)
	a.writes.Store(0)
	a.alive(4*day + time.Hour)
	if n := a.writes.Load(); n != 0 || a.heard("Expiring") != 0 {
		t.Errorf("%d writes for a cluster that only got older", n)
	}
	a.alive(9*day - time.Second)
	a.deleted(9 * day)
	if a.heard("Expired") != 1 {
		t.Error("no event for the deletion")
	}
}

// TestLongPeriod uses periods that a time.Duration cannot hold. An overflow would delete the cluster at once.
func TestLongPeriod(t *testing.T) {
	a := newAging(t, "long-period", "999998d", "999999d")
	if vc := a.alive(400 * day); vc.Status.ExpiresAt.Year() < 2200 {
		t.Errorf("end %s", vc.Status.ExpiresAt)
	}
}

func TestIdleEndHasAFullNotice(t *testing.T) {
	a := newAging(t, "idle", "10d", "90d")
	a.wantEnd(a.alive(time.Hour), v1alpha1.ExpiryIdle, 10*day)
	if vc := a.alive(9*day - time.Second); vc.Status.IdleNoticeSince != nil {
		t.Error("the notice begins too early")
	}
	a.heard("Expiring")
	vc := a.alive(9*day + 6*time.Hour)
	if since := vc.Status.IdleNoticeSince; since == nil || !since.Time.Equal(a.now.Truncate(time.Second)) || a.heard("Expiring") != 1 {
		t.Errorf("notice since %v", since)
	}
	a.writes.Store(0)
	a.alive(9*day + 7*time.Hour)
	if n := a.writes.Load(); n != 0 {
		t.Errorf("%d writes during the notice", n)
	}
	a.alive(10 * day)
	a.alive(10*day + 6*time.Hour - time.Second)
	a.deleted(10*day + 6*time.Hour)

	short := newAging(t, "idle-short", "2h", "")
	short.alive(time.Hour)
	short.alive(2*time.Hour - time.Second)
	short.deleted(2 * time.Hour)
}

func TestActivityMovesTheIdleEnd(t *testing.T) {
	a := newAging(t, "active", "10d", "")
	a.alive(9 * day)
	a.annotate(a.stamp(9*day + time.Hour))
	vc := a.alive(9*day + 2*time.Hour)
	a.wantEnd(vc, v1alpha1.ExpiryIdle, 19*day+time.Hour)
	if vc.Status.IdleNoticeSince != nil {
		t.Error("the old notice still counts")
	}

	// Neither an older annotation, nor a broken one, nor none takes the known activity back.
	for _, value := range []string{a.stamp(0), "yesterday", "1767225600", "0000-00-00T00:00:00Z", strings.Repeat("9", 5000), ""} {
		a.annotate(value)
		a.wantEnd(a.alive(12*day), v1alpha1.ExpiryIdle, 19*day+time.Hour)
	}
	a.alive(18*day + time.Hour)
	a.deleted(19*day + time.Hour)
}

func TestBrokenAnnotation(t *testing.T) {
	a := newAging(t, "broken", "10d", "")
	a.annotate("now\nplease keep")
	a.wantEnd(a.alive(day), v1alpha1.ExpiryIdle, 10*day)
	found := false
	for len(a.events.Events) > 0 {
		e := <-a.events.Events
		found = found || strings.Contains(e, "InvalidActivity")
		if strings.Contains(e, "please") {
			t.Errorf("the event repeats the value: %s", e)
		}
	}
	if !found {
		t.Error("no event")
	}
	a.alive(day)
	if a.heard("InvalidActivity") != 0 {
		t.Error("a second event for the same value")
	}
	a.alive(9 * day)
	a.deleted(10 * day)
}

func TestAnnotationFromTheFuture(t *testing.T) {
	a := newAging(t, "future", "10d", "30d")
	a.annotate(a.stamp(5000 * day))
	vc := a.alive(day)
	if last := vc.Status.LastActivity.Time; last.After(a.now) || a.now.Sub(last) > futureStep {
		t.Errorf("last activity %s, now %s", last, a.now)
	}
	a.now = vc.Status.LastActivity.Add(time.Second)
	a.mustReconcile(a.name)
	a.writes.Store(0)
	a.now = a.now.Add(time.Minute)
	a.mustReconcile(a.name)
	if n := a.writes.Load(); n != 0 {
		t.Errorf("%d writes a minute later", n)
	}
	a.alive(29 * day)
	a.deleted(30 * day)

	b := newAging(t, "future-gone", "10d", "")
	b.annotate(b.stamp(5000 * day))
	b.alive(day)
	b.annotate("")
	if end := b.alive(2 * day).Status.ExpiresAt; end.After(b.created.Add(11 * day)) {
		t.Errorf("the future time stayed: %s", end)
	}
}

func TestStoppedConsole(t *testing.T) {
	a := newAging(t, "console-away", "10d", "60d")
	a.lease(0, 9*day)
	if a.alive(9*day).Status.IdleNoticeSince == nil {
		t.Fatal("no notice with a live console")
	}
	vc := a.alive(9*day + 4*time.Minute)
	if vc.Status.IdleNoticeSince != nil {
		t.Error("the notice goes on without the console")
	}
	a.alive(30 * day)

	// The console is back, and the notice starts from the beginning.
	a.lease(30*day, 30*day)
	a.alive(30*day + time.Minute)
	a.lease(30*day, 31*day)
	a.alive(31*day + time.Minute - time.Second)

	// It was away for a while that no reconcile saw.
	a.lease(31*day, 31*day+time.Minute)
	a.alive(31*day + time.Minute)
	a.lease(31*day, 32*day+time.Minute)
	a.deleted(32*day + time.Minute)

	b := newAging(t, "console-never", "10d", "20d")
	b.lease(0, 0)
	b.alive(20*day - time.Second)
	b.deleted(20 * day) // The highest age does not need the console.

	c := newAging(t, "console-absent", "10d", "")
	c.ConsoleLease = "fastcluster-console"
	if err := api.Delete(t.Context(), &coordinationv1.Lease{ObjectMeta: metav1.ObjectMeta{Namespace: operatorNamespace, Name: c.ConsoleLease}}); err != nil {
		t.Fatal(err)
	}
	c.alive(9 * day)
	c.alive(100 * day)
}

func TestBrokenLease(t *testing.T) {
	a := newAging(t, "lease-broken", "10d", "")
	a.lease(0, 9*day)
	a.alive(9 * day)
	since := a.now.Truncate(time.Second)
	a.lease(0, 400*day) // Renewed in the future.
	if a.alive(10*day).Status.IdleNoticeSince != nil {
		t.Error("a Lease from the future counts")
	}
	a.lease(400*day, 10*day)
	if a.alive(10*day).Status.IdleNoticeSince != nil {
		t.Error("a Lease acquired in the future counts")
	}
	a.lease(0, 10*day)
	a.alive(10 * day)

	// An error is no answer: nothing is deleted, and the notice stays.
	a.lease(0, 11*day)
	reader := a.APIReader
	a.APIReader = leaseReader(func() error { return errors.New("no answer") })
	if got := a.alive(11 * day).Status.IdleNoticeSince; got == nil || got.Time.Equal(since) {
		t.Errorf("notice since %v", got)
	}
	a.APIReader = reader
	a.deleted(11 * day)
}

func leaseReader(fail func() error) client.Reader {
	return interceptor.NewClient(asOperator, interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, o client.Object, opts ...client.GetOption) error {
			if key.Name == "fastcluster-console" {
				if err := fail(); err != nil {
					return err
				}
			}
			return c.Get(ctx, key, o, opts...)
		},
	})
}

// TestClockJumps moves the clock of the operator and leaves the one of the API server.
func TestClockJumps(t *testing.T) {
	a := newAging(t, "clock", "10d", "60d")
	server := a.created.Add(day)
	a.ServerNow = func(context.Context) (time.Time, error) { return server, nil }
	a.alive(100 * day) // MaxAge by a wrong clock.
	a.alive(20 * day)  // The notice begins by a wrong clock,
	a.alive(21 * day)  // and is over by a wrong clock.
	vc := a.alive(day) // The clock is right again.
	a.wantEnd(vc, v1alpha1.ExpiryIdle, 10*day)
	if vc.Status.IdleNoticeSince != nil {
		t.Error("the notice of the wrong clock stayed")
	}
	a.alive(20 * day)
	vc = a.alive(9*day + time.Hour) // The notice of the wrong clock began in the future.
	if !vc.Status.IdleNoticeSince.Time.Equal(a.now.Truncate(time.Second)) {
		t.Errorf("notice since %s", vc.Status.IdleNoticeSince)
	}
	a.alive(-5 * day)
	a.wantEnd(a.alive(2*day), v1alpha1.ExpiryIdle, 10*day)

	a.ServerNow = func(context.Context) (time.Time, error) { return time.Time{}, errors.New("no answer") }
	a.alive(60 * day)
	server = a.created.Add(60*day - consoleTimeout)
	a.ServerNow = func(context.Context) (time.Time, error) { return server, nil }
	a.deleted(60 * day)
}

func TestServerTime(t *testing.T) {
	now := ServerTime(asOperator, operatorNamespace)
	got, err := now(t.Context())
	if err != nil || time.Since(got).Abs() > time.Minute {
		t.Errorf("%s, %v", got, err)
	}
	leases := &coordinationv1.LeaseList{}
	if err := api.List(t.Context(), leases, client.InNamespace(operatorNamespace)); err != nil {
		t.Fatal(err)
	}
	for _, l := range leases.Items {
		if strings.HasPrefix(l.Name, "clock-") {
			t.Error("the Lease was stored")
		}
	}
}

// TestRestartKeepsTheNotice uses a new operator for each step.
func TestRestartKeepsTheNotice(t *testing.T) {
	a := newAging(t, "restart", "10d", "")
	since := a.alive(9 * day).Status.IdleNoticeSince
	restart := func() {
		a.harness = newHarness(t)
	}
	restart()
	if got := a.alive(9*day + time.Hour).Status.IdleNoticeSince; !got.Equal(since) {
		t.Errorf("notice since %v, before the restart %v", got, since)
	}
	restart()
	a.alive(10*day - time.Second)
	restart()
	a.deleted(10 * day)

	// An operator that was away for long gives a notice first.
	b := newAging(t, "restart-late", "10d", "")
	b.alive(day)
	b.harness = newHarness(t)
	b.alive(50 * day)
	b.alive(51*day - time.Second)
	b.deleted(51 * day)
}

// TestDeletionReadsTheLiveObject gives the operator a cache that has not seen the last change.
func TestDeletionReadsTheLiveObject(t *testing.T) {
	a := newAging(t, "stale-cache", "10d", "")
	a.alive(9 * day)
	stale := &v1alpha1.VirtualCluster{}
	a.get(stale, "", a.name)
	a.annotate(a.stamp(9*day + time.Hour))
	fresh := a.Client
	a.Client = interceptor.NewClient(fresh.(client.WithWatch), interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, o client.Object, opts ...client.GetOption) error {
			if vc, ok := o.(*v1alpha1.VirtualCluster); ok {
				stale.DeepCopyInto(vc)
				return nil
			}
			return c.Get(ctx, key, o, opts...)
		},
	})
	a.alive(10 * day)

	// Somebody uses the cluster between the last look and the deletion.
	b := newAging(t, "late-activity", "10d", "")
	b.alive(9 * day)
	b.ServerNow = func(context.Context) (time.Time, error) {
		b.annotate(b.stamp(10 * day))
		return b.now, nil
	}
	b.now = b.created.Add(10 * day)
	if err := b.reconcile(b.name); !apierrors.IsConflict(err) {
		t.Errorf("want a conflict, got %v", err)
	}
	b.wantEnd(b.alive(10*day+time.Minute), v1alpha1.ExpiryIdle, 20*day)
}

func TestOperatorReadsOnlyTheLeaseOfTheConsole(t *testing.T) {
	a := newAging(t, "lease-rights", "", "")
	a.lease(0, 0)
	lease := func(name string) *coordinationv1.Lease {
		return &coordinationv1.Lease{ObjectMeta: metav1.ObjectMeta{Namespace: operatorNamespace, Name: name}}
	}
	other := lease("another")
	if err := api.Create(t.Context(), other); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = api.Delete(context.Background(), other) })
	console := lease("fastcluster-console")
	if err := asOperator.Get(t.Context(), client.ObjectKeyFromObject(console), console); err != nil {
		t.Error(err)
	}
	console.Spec.RenewTime = new(metav1.NewMicroTime(time.Now()))
	for what, err := range map[string]error{
		"reads another Lease":              asOperator.Get(t.Context(), client.ObjectKeyFromObject(other), lease("")),
		"lists Leases":                     asOperator.List(t.Context(), &coordinationv1.LeaseList{}, client.InNamespace(operatorNamespace)),
		"renews the Lease of the console":  asOperator.Update(t.Context(), console),
		"deletes the Lease of the console": asOperator.Delete(t.Context(), console),
	} {
		if !apierrors.IsForbidden(err) {
			t.Errorf("the operator %s: %v", what, err)
		}
	}
}
