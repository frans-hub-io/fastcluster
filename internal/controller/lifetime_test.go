// Copyright The FastCluster Authors.
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	coordinationv1 "k8s.io/api/coordination/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/frans-hub-io/fastcluster/api/v1beta1"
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
	vc.Spec.Lifetime = v1beta1.Lifetime{IdleTimeout: v1beta1.Period(idleTimeout), MaxAge: v1beta1.Period(maxAge)}
	h.create(vc)
	return &aging{harness: h, name: name, created: vc.CreationTimestamp.Time}
}

// at reconciles at a time after the creation.
func (a *aging) at(age time.Duration) *v1beta1.VirtualCluster {
	a.t.Helper()
	a.now = a.created.Add(age)
	return a.mustReconcile(a.name)
}

func (a *aging) alive(age time.Duration) *v1beta1.VirtualCluster {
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
	vc := &v1beta1.VirtualCluster{}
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

func (a *aging) wantEnd(vc *v1beta1.VirtualCluster, reason v1beta1.ExpiryReason, age time.Duration) {
	a.t.Helper()
	if s := vc.Status; s.ExpiresAt == nil || !s.ExpiresAt.Time.Equal(a.created.Add(age)) || s.ExpiryReason != reason {
		a.t.Errorf("end %v for %q, want %s for %q", s.ExpiresAt, s.ExpiryReason, a.created.Add(age), reason)
	}
}

func TestNoLifetime(t *testing.T) {
	a := newAging(t, "forever", "", "")
	vc := a.alive(9000 * day)
	if s := vc.Status; s.ExpiresAt != nil || s.ExpiryReason != "" || s.LastActivity == nil || meta.FindStatusCondition(s.Conditions, v1beta1.ConditionExpiring) != nil {
		t.Errorf("%+v", s)
	}
}

func TestMaxAge(t *testing.T) {
	a := newAging(t, "max-age", "", "9d")
	vc := a.alive(2*day - time.Second)
	a.wantEnd(vc, v1beta1.ExpiryMaxAge, 9*day)
	if meta.FindStatusCondition(vc.Status.Conditions, v1beta1.ConditionExpiring) != nil || a.heard("Expiring") != 0 {
		t.Error("the condition Expiring is there more than 7 days before the end")
	}
	c := meta.FindStatusCondition(a.alive(2*day).Status.Conditions, v1beta1.ConditionExpiring)
	if c == nil || c.Status != metav1.ConditionTrue || c.Reason != "MaxAge" || a.heard("Expiring") != 1 {
		t.Errorf("condition %+v", c)
	}
	a.annotate(a.stamp(3 * day)) // Activity does not move this end.
	a.wantEnd(a.alive(4*day), v1beta1.ExpiryMaxAge, 9*day)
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

func TestMetricOfTheHour(t *testing.T) {
	for set, want := range map[time.Duration]float64{0: 3600, time.Hour: 3600, 2 * time.Minute: 120} {
		registry := prometheus.NewRegistry()
		registry.MustRegister(hourMetric{&Reconciler{LifetimeHour: set}})
		families, err := registry.Gather()
		if err != nil {
			t.Fatal(err)
		}
		if f := families[0]; f.GetName() != "fastcluster_lifetime_hour_seconds" || f.GetMetric()[0].GetGauge().GetValue() != want {
			t.Errorf("%s: %v", set, f)
		}
	}
}

// TestRehearsal shortens the hour of the lifetimes, not the clocks: nothing ends without a full notice.
func TestRehearsal(t *testing.T) {
	a := newAging(t, "rehearsal", "4h", "30d")
	a.LifetimeHour = 2 * time.Minute
	vc := a.alive(4*time.Minute - time.Second)
	a.wantEnd(vc, v1beta1.ExpiryIdle, 8*time.Minute)
	if a.expiring(vc) != "" {
		t.Error("the notice begins too early")
	}
	if a.expiring(a.alive(4*time.Minute)) == "" {
		t.Error("no notice")
	}
	a.alive(8*time.Minute - time.Second)
	a.deleted(8 * time.Minute)
}

func TestIdleEndHasAFullNotice(t *testing.T) {
	a := newAging(t, "idle", "10d", "90d")
	a.wantEnd(a.alive(time.Hour), v1beta1.ExpiryIdle, 10*day)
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
	a.wantEnd(vc, v1beta1.ExpiryIdle, 19*day+time.Hour)
	if vc.Status.IdleNoticeSince != nil {
		t.Error("the old notice still counts")
	}

	// Neither an older annotation, nor a broken one, nor none takes the known activity back.
	for _, value := range []string{a.stamp(0), "yesterday", "1767225600", "0000-00-00T00:00:00Z", strings.Repeat("9", 5000), ""} {
		a.annotate(value)
		a.wantEnd(a.alive(12*day), v1beta1.ExpiryIdle, 19*day+time.Hour)
	}
	a.alive(18*day + time.Hour)
	a.deleted(19*day + time.Hour)
}

func TestBrokenAnnotation(t *testing.T) {
	a := newAging(t, "broken", "10d", "")
	a.annotate("now\nplease keep")
	a.wantEnd(a.alive(day), v1beta1.ExpiryIdle, 10*day)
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
	a := newAging(t, "future", "10d", "")
	a.annotate(a.stamp(5000 * day))
	vc := a.alive(day)
	a.wantEnd(vc, v1beta1.ExpiryIdle, 10*day)
	if a.heard("InvalidActivity") != 1 {
		t.Error("no event")
	}
	a.alive(day + time.Hour)
	if a.heard("InvalidActivity") != 0 {
		t.Error("a second event for the same value")
	}
	a.alive(9 * day)
	a.deleted(10 * day)

	// Clocks may differ a little.
	b := newAging(t, "future-near", "10d", "")
	b.annotate(b.stamp(day + consoleTimeout))
	last := b.alive(day).Status.LastActivity.Time
	if last.After(b.now) || b.now.Sub(last) > futureStep || b.heard("InvalidActivity") != 0 {
		t.Errorf("last activity %s, now %s", last, b.now)
	}
	b.wantEnd(b.alive(2*day), v1beta1.ExpiryIdle, 11*day+consoleTimeout)
	b.annotate(b.stamp(2*day + consoleTimeout + time.Second))
	b.wantEnd(b.alive(2*day), v1beta1.ExpiryIdle, 11*day+consoleTimeout)
	if b.heard("InvalidActivity") != 1 {
		t.Error("no event for a value just above the limit")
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
	held := func(vc *v1beta1.VirtualCluster, what, why string) {
		t.Helper()
		if text := a.expiring(vc); !strings.Contains(text, what) || !strings.Contains(text, why) || a.heard("Expiring") != 1 {
			t.Errorf("the owner reads %q, or there is not one event", text)
		}
	}
	held(a.alive(100*day), "is over, but it is not deleted", "clocks") // MaxAge by a wrong clock.
	a.writes.Store(0)
	a.alive(100*day + time.Minute)
	if n := a.writes.Load(); n != 0 || a.heard("Expiring") != 0 {
		t.Errorf("%d writes for a deletion that is still held back", n)
	}
	vc := a.alive(20 * day)
	held(vc, "cannot start", "clocks")
	if vc.Status.IdleNoticeSince != nil {
		t.Error("a notice began by a wrong clock")
	}
	vc = a.alive(day) // The clock is right again.
	a.wantEnd(vc, v1beta1.ExpiryIdle, 10*day)
	if a.expiring(vc) != "" {
		t.Error("the text of the wrong clock stayed")
	}
	a.alive(-5 * day)
	a.wantEnd(a.alive(2*day), v1beta1.ExpiryIdle, 10*day)

	a.heard("Expiring")
	a.ServerNow = func(context.Context) (time.Time, error) { return time.Time{}, errors.New("quota zzleak") }
	held(a.alive(60*day), "is over, but it is not deleted", "does not tell its time")
	a.ServerNow = func(context.Context) (time.Time, error) { return a.created.Add(60*day - consoleTimeout), nil }
	a.deleted(60 * day)
}

// TestClockBehindStartsNoNotice corrects the clock of an operator that was a day behind.
func TestClockBehindStartsNoNotice(t *testing.T) {
	a := newAging(t, "clock-behind", "10d", "")
	a.alive(day)
	a.ServerNow = func(context.Context) (time.Time, error) { return a.created.Add(15 * day), nil }
	if vc := a.alive(14 * day); vc.Status.IdleNoticeSince != nil {
		t.Error("a notice began by a wrong clock")
	}
	a.ServerNow = func(context.Context) (time.Time, error) { return a.now, nil }
	a.alive(15*day + time.Minute)
	a.alive(16 * day)
	a.deleted(16*day + time.Minute)
}

// TestClockProblemUsesAFreshTime has a reconcile that began long before the comparison.
func TestClockProblemUsesAFreshTime(t *testing.T) {
	a := newAging(t, "clock-fresh", "", "9d")
	a.now = a.created.Add(9 * day)
	calls := 0
	a.Now = func() time.Time {
		if calls++; calls == 1 {
			return a.now
		}
		return a.now.Add(time.Hour)
	}
	a.ServerNow = func(context.Context) (time.Time, error) { return a.now, nil }
	if vc := a.mustReconcile(a.name); !vc.DeletionTimestamp.IsZero() || !strings.Contains(a.expiring(vc), "clocks") {
		t.Error("the comparison uses the time of the start")
	}
}

// TestClockCorrectedDuringAReconcile corrects a wrong clock after each number of looks at it.
func TestClockCorrectedDuringAReconcile(t *testing.T) {
	a := newAging(t, "clock-step", "", "9d")
	a.alive(day)
	right := a.created.Add(2 * day)
	a.ServerNow = func(context.Context) (time.Time, error) { return right, nil }
	for wrong := range 10 {
		calls := 0
		a.Now = func() time.Time {
			if calls++; calls <= wrong {
				return right.Add(30 * day)
			}
			return right
		}
		vc := a.mustReconcile(a.name)
		if vc.Name == "" || !vc.DeletionTimestamp.IsZero() {
			t.Fatalf("deleted at the age of 2 days after %d looks at a wrong clock", wrong)
		}
	}
}

func TestClockThatGoesBackKeepsTheActivity(t *testing.T) {
	a := newAging(t, "clock-back", "10d", "")
	a.annotate(a.stamp(5 * day))
	a.alive(5*day + time.Hour)
	a.ServerNow = func(context.Context) (time.Time, error) { return a.created.Add(5*day + time.Hour), nil }
	a.alive(2 * day)
	a.annotate("")
	a.wantEnd(a.alive(5*day+2*time.Hour), v1beta1.ExpiryIdle, 15*day)

	// The server confirms that the known time is in the future.
	a.ServerNow = func(context.Context) (time.Time, error) { return a.now, nil }
	if vc := a.alive(3 * day); vc.Status.LastActivity.After(a.now) {
		t.Errorf("last activity %s, now %s", vc.Status.LastActivity, a.now)
	}
}

// TestNoticeOfAnEarlierEnd has an operator that is away while the owner uses the cluster and a new window opens.
func TestNoticeOfAnEarlierEnd(t *testing.T) {
	a := newAging(t, "earlier-end", "10d", "")
	a.lease(0, 9*day)
	if a.alive(9*day).Status.IdleNoticeSince == nil {
		t.Fatal("no notice")
	}
	a.annotate(a.stamp(9*day + time.Hour))
	back := 19*day + 30*time.Minute
	a.lease(0, back)
	a.alive(back)
	a.lease(0, 19*day+time.Hour)
	a.alive(19*day + time.Hour)
	a.lease(0, back+day-time.Second)
	a.alive(back + day - time.Second)
	a.deleted(back + day)
}

func (a *aging) set(change func(*v1beta1.VirtualClusterSpec)) {
	a.t.Helper()
	vc := &v1beta1.VirtualCluster{}
	a.get(vc, "", a.name)
	before := vc.DeepCopy()
	change(&vc.Spec)
	if err := api.Patch(a.t.Context(), vc, client.MergeFrom(before)); err != nil {
		a.t.Fatal(err)
	}
}

func (a *aging) expiring(vc *v1beta1.VirtualCluster) string {
	if c := meta.FindStatusCondition(vc.Status.Conditions, v1beta1.ConditionExpiring); c != nil {
		return c.Message
	}
	return ""
}

func TestChangedLifetimeHasAFullNotice(t *testing.T) {
	for name, c := range map[string]struct{ before, after v1beta1.Lifetime }{
		"idle-shorter":    {v1beta1.Lifetime{IdleTimeout: "100d"}, v1beta1.Lifetime{IdleTimeout: "1h"}},
		"idle-in-notice":  {v1beta1.Lifetime{IdleTimeout: "41d"}, v1beta1.Lifetime{IdleTimeout: "1h"}},
		"max-age-added":   {v1beta1.Lifetime{}, v1beta1.Lifetime{MaxAge: "30d"}},
		"max-age-lowered": {v1beta1.Lifetime{MaxAge: "41d"}, v1beta1.Lifetime{MaxAge: "30d"}},
		"both":            {v1beta1.Lifetime{}, v1beta1.Lifetime{IdleTimeout: "1h", MaxAge: "2h"}},
	} {
		t.Run(name, func(t *testing.T) {
			a := newAging(t, "changed-"+name, string(c.before.IdleTimeout), string(c.before.MaxAge))
			a.alive(day)
			a.alive(40 * day)
			a.heard("Expiring")
			a.set(func(s *v1beta1.VirtualClusterSpec) { s.Lifetime = c.after })
			seen := 40*day + time.Hour
			vc := a.alive(seen)
			if text := a.expiring(vc); !strings.Contains(text, a.stamp(seen+day)) || a.heard("Expiring") != 1 {
				t.Errorf("the owner reads %q, or there is not one event", text)
			}
			a.wantEnd(vc, vc.Status.ExpiryReason, seen+day)

			// Another change of the spec does not start it again, and neither does a new operator.
			a.set(func(s *v1beta1.VirtualClusterSpec) { s.Owner.Name = "other@example.com" })
			a.harness = newHarness(t)
			a.alive(seen + 12*time.Hour)
			a.set(func(s *v1beta1.VirtualClusterSpec) { s.Owner.Name = "third@example.com" })
			a.alive(seen + day - time.Second)
			a.deleted(seen + day)
		})
	}
}

// TestLifetimeChangeThatNobodySaw changes the lifetime while no operator runs, or while its clock is wrong.
func TestLifetimeChangeThatNobodySaw(t *testing.T) {
	a := newAging(t, "changed-unseen", "", "")
	a.set(func(s *v1beta1.VirtualClusterSpec) { s.Lifetime.MaxAge = "1h" })
	a.alive(5 * day)
	a.alive(6*day - time.Second)
	a.deleted(6 * day)

	b := newAging(t, "changed-clock", "100d", "")
	b.alive(20 * day)
	b.set(func(s *v1beta1.VirtualClusterSpec) { s.Lifetime = v1beta1.Lifetime{IdleTimeout: "1h", MaxAge: "2h"} })
	b.ServerNow = func(context.Context) (time.Time, error) { return b.created.Add(20 * day), nil }
	if vc := b.alive(40 * day); !strings.Contains(b.expiring(vc), "cannot start") || vc.Status.Lifetime.IdleTimeout != "100d" {
		t.Errorf("the owner reads %q, seen %+v", b.expiring(vc), vc.Status.Lifetime)
	}
	b.ServerNow = func(context.Context) (time.Time, error) { return b.now, nil }
	b.alive(20*day + time.Hour)
	b.alive(21*day + time.Hour - time.Second)
	b.deleted(21*day + time.Hour)

	// The clock can be trusted again a moment after the change could not be recorded.
	d := newAging(t, "changed-moment", "240h", "")
	d.alive(9 * day)
	d.set(func(s *v1beta1.VirtualClusterSpec) { s.Lifetime.IdleTimeout = "230h" })
	calls := 0
	d.ServerNow = func(context.Context) (time.Time, error) {
		if calls++; calls <= 2 {
			return time.Time{}, errors.New("no answer")
		}
		return d.now, nil
	}
	d.alive(10 * day)

	// A cluster that was created with its lifetime gets no extra time.
	c := newAging(t, "created-old", "", "1h")
	c.deleted(time.Hour)
}

func TestIdleTextNamesTheRemedy(t *testing.T) {
	a := newAging(t, "idle-text", "7d", "")
	a.annotate(a.stamp(time.Hour))
	if text := a.expiring(a.alive(2 * time.Hour)); text != "" || a.heard("Expiring") != 0 {
		t.Errorf("an hour after somebody used the cluster: %q", text)
	}
	if text := a.expiring(a.alive(7 * day)); !strings.Contains(text, "credential") || !strings.Contains(text, "keep it") {
		t.Errorf("no remedy in %q", text)
	}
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
	stale := &v1beta1.VirtualCluster{}
	a.get(stale, "", a.name)
	a.annotate(a.stamp(9*day + time.Hour))
	fresh := a.Client
	a.Client = interceptor.NewClient(fresh.(client.WithWatch), interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, o client.Object, opts ...client.GetOption) error {
			if vc, ok := o.(*v1beta1.VirtualCluster); ok {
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
	b.wantEnd(b.alive(10*day+time.Minute), v1beta1.ExpiryIdle, 20*day)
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
