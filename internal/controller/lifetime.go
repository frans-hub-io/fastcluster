// Copyright The FastCluster Authors.
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"fmt"
	"math"
	"strconv"
	"time"

	coordinationv1 "k8s.io/api/coordination/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/frans-hub-io/fastcluster/api/v1beta1"
	"github.com/frans-hub-io/fastcluster/internal/names"
)

const (
	// Both in hours of a lifetime.
	expiryWarning = 7 * 24
	longestNotice = 24
	// consoleTimeout is how old the Lease of a live console can be. Clocks may differ by as much.
	consoleTimeout = 3 * time.Minute
	// futureStep keeps an activity in the future, which counts as now, from changing the status each time.
	futureStep = 5 * time.Minute
)

// lifetime deletes a cluster whose time is over. Otherwise it sets the end in the status. It returns whether the reconcile
// stops here, and when to look again, or zero.
func (r *Reconciler) lifetime(ctx context.Context, vc *v1beta1.VirtualCluster, now time.Time) (stop bool, next time.Duration, err error) {
	before := vc.DeepCopy()
	due, next, err := r.end(ctx, vc, now)
	if err != nil {
		return true, 0, reconcile.TerminalError(err)
	}
	if !due {
		r.announceEnd(before, vc)
		return false, next, nil
	}

	// The cache may not have the last activity yet, and a notice counts only when it was stored.
	live := &v1beta1.VirtualCluster{}
	if err := r.APIReader.Get(ctx, client.ObjectKeyFromObject(vc), live); err != nil {
		return true, 0, client.IgnoreNotFound(err)
	}
	if live.UID != vc.UID || !live.DeletionTimestamp.IsZero() {
		return true, 0, nil
	}
	// The decision and the comparison of the clocks use one time.
	now = r.Now()
	if due, _, err = r.end(ctx, live, now); err != nil {
		return true, 0, reconcile.TerminalError(err)
	} else if !due {
		return true, retryPeriod, nil
	}
	if problem := r.clockProblem(ctx, now); problem != "" {
		setExpiring(vc, "the time of the virtual cluster is over, but it is not deleted: "+problem)
		r.announceEnd(before, vc)
		return false, 0, nil
	}
	log.FromContext(ctx).Info("Deleting a virtual cluster at its end", "expiresAt", live.Status.ExpiresAt, "reason", live.Status.ExpiryReason)
	r.Events.Eventf(live, nil, corev1.EventTypeNormal, "Expired", "Delete", "the lifetime of the virtual cluster is over: %s", live.Status.ExpiryReason)
	return true, 0, client.IgnoreNotFound(r.Delete(ctx, live, client.Preconditions{UID: &live.UID, ResourceVersion: &live.ResourceVersion}))
}

// end computes the lifetime part of the status and reports whether the cluster must be deleted now, or how long until
// something changes.
func (r *Reconciler) end(ctx context.Context, vc *v1beta1.VirtualCluster, now time.Time) (due bool, next time.Duration, err error) {
	hour := r.hour()
	longest := longestNotice * hour
	idleTimeout, err := duration(vc.Spec.Lifetime.IdleTimeout, hour)
	if err != nil {
		return false, 0, err
	}
	maxAge, err := duration(vc.Spec.Lifetime.MaxAge, hour)
	if err != nil {
		return false, 0, err
	}
	s := &vc.Status
	s.LastActivity = r.lastActivity(ctx, vc, now)
	problem := r.observeLifetime(ctx, vc, now)

	idleEnd, last, notice := s.LastActivity.Add(idleTimeout), vc.CreationTimestamp.Add(maxAge), min(longest, idleTimeout/2)
	if changed := s.Lifetime.ChangedAt; changed != nil {
		earliest := changed.Add(longest)
		if last.Before(earliest) {
			last = earliest
		}
		if idleEnd.Before(earliest) {
			idleEnd, notice = earliest, longest
		}
	}
	switch {
	case maxAge > 0 && (idleTimeout == 0 || !now.Before(last) || !idleEnd.Before(last)):
		s.ExpiresAt, s.ExpiryReason, s.IdleNoticeSince = new(metav1.NewTime(last)), v1beta1.ExpiryMaxAge, nil
		switch over := !now.Before(last); {
		case over && problem != "":
			setExpiring(vc, "the new lifetime of the virtual cluster is over, but its notice period cannot start: "+problem)
			return false, 0, nil
		case last.Sub(now) > expiryWarning*hour:
			meta.RemoveStatusCondition(&s.Conditions, v1beta1.ConditionExpiring)
		default:
			setExpiring(vc, "the virtual cluster will be deleted at "+last.UTC().Format(time.RFC3339))
		}
		return !now.Before(last), max(0, last.Sub(now)), nil
	case idleTimeout == 0:
		s.ExpiresAt, s.ExpiryReason, s.IdleNoticeSince = nil, "", nil
		meta.RemoveStatusCondition(&s.Conditions, v1beta1.ConditionExpiring)
		return false, 0, nil
	}
	s.ExpiresAt, s.ExpiryReason = new(metav1.NewTime(idleEnd)), v1beta1.ExpiryIdle

	noticeStart := idleEnd.Add(-notice)
	if now.Before(noticeStart) {
		s.IdleNoticeSince = nil
		meta.RemoveStatusCondition(&s.Conditions, v1beta1.ConditionExpiring)
		return false, noticeStart.Sub(now), nil
	}
	const unused = "nobody has used the virtual cluster for a while; fetch a credential for it or keep it in the console, or it will be deleted "
	alive, since, err := r.console(ctx, now)
	if err != nil {
		// The notice stays as it is, and nothing is deleted without an answer.
		log.FromContext(ctx).Error(err, "Cannot read the Lease of the console")
		setExpiring(vc, unused+"when the operator can read the Lease of the console again and the notice period is over")
		return false, 0, nil
	}
	if !alive {
		s.IdleNoticeSince = nil
		setExpiring(vc, unused+"after a notice period, which starts when the console is back")
		return false, 0, nil
	}
	if began := s.IdleNoticeSince; problem != "" || began == nil || began.After(now) || began.Time.Before(since) || began.Time.Before(noticeStart) {
		if problem == "" {
			problem = r.clockProblem(ctx, now)
		}
		if problem != "" {
			s.IdleNoticeSince = nil
			setExpiring(vc, unused+"after a notice period, which cannot start: "+problem)
			return false, 0, nil
		}
		s.IdleNoticeSince = new(metav1.NewTime(now.Truncate(time.Second)))
	}
	at := idleEnd
	if full := s.IdleNoticeSince.Add(notice); full.After(at) {
		at = full
	}
	setExpiring(vc, unused+"at "+at.UTC().Format(time.RFC3339))
	return !now.Before(at), max(0, at.Sub(now)), nil
}

// observeLifetime records the lifetime of the spec and when it changed. Only a cluster that was created with its lifetime
// has no such time. A change is not recorded, and the reason is returned, while the clock cannot be trusted.
func (r *Reconciler) observeLifetime(ctx context.Context, vc *v1beta1.VirtualCluster, now time.Time) (problem string) {
	s := &vc.Status
	observed := v1beta1.ObservedLifetime{Lifetime: vc.Spec.Lifetime}
	if s.Lifetime == nil {
		s.Lifetime = &v1beta1.ObservedLifetime{}
		if vc.Generation == 1 && s.ObservedGeneration == 0 {
			s.Lifetime = &observed
			return ""
		}
	} else if s.Lifetime.Lifetime == vc.Spec.Lifetime {
		return ""
	}
	if problem := r.clockProblem(ctx, now); problem != "" {
		return problem
	}
	observed.ChangedAt = new(metav1.NewTime(now.Truncate(time.Second)))
	s.Lifetime = &observed
	return ""
}

// clockProblem compares the time of a decision with the clock of the API server. It returns a fixed text when they differ or
// when there is no answer.
func (r *Reconciler) clockProblem(ctx context.Context, now time.Time) string {
	server, err := r.ServerNow(ctx)
	if err != nil {
		log.FromContext(ctx).Error(err, "Cannot get the time of the API server")
		return "the API server does not tell its time, see the log of the operator"
	}
	if ahead := now.Sub(server); ahead.Abs() > consoleTimeout {
		log.FromContext(ctx).Info("The clocks of the operator and the API server differ", "ahead", ahead.String())
		return "the clocks of the operator and the API server differ by more than 3 minutes"
	}
	return ""
}

// lastActivity is the latest of the creation, the annotation and what the status knows already. So an annotation that is
// lost or broken takes no time away from the cluster, and neither does a clock that goes back.
func (r *Reconciler) lastActivity(ctx context.Context, vc *v1beta1.VirtualCluster, now time.Time) *metav1.Time {
	last := vc.CreationTimestamp.Time
	consider := func(t time.Time) {
		if t.After(last) {
			last = t
		}
	}
	past := func(t time.Time) time.Time {
		if t.After(now) {
			return now.Truncate(futureStep)
		}
		return t
	}
	if known := vc.Status.LastActivity; known != nil {
		if known.Sub(now) > consoleTimeout && r.clockProblem(ctx, now) == "" {
			consider(past(known.Time)) // It was written by a wrong clock.
		} else {
			consider(known.Time)
		}
	}
	if text, found := vc.Annotations[names.AnnotationLastActivity]; found {
		problem := ""
		if at, err := time.Parse(time.RFC3339, text); err != nil {
			problem = "is not a time in RFC 3339"
		} else if at.Sub(now) > consoleTimeout {
			problem = "is more than 3 minutes in the future"
		} else {
			consider(past(at.Truncate(time.Second)))
		}
		if problem != "" {
			if known, _ := r.badActivity.Swap(vc.UID, text); known != text {
				r.Events.Eventf(vc, nil, corev1.EventTypeWarning, "InvalidActivity", "Reconcile", "the annotation %s %s and is ignored", names.AnnotationLastActivity, problem)
			}
		}
	}
	return new(metav1.NewTime(last))
}

// console reports whether the console works, and since when without a gap. Without a console the Lease plays no part.
func (r *Reconciler) console(ctx context.Context, now time.Time) (alive bool, since time.Time, err error) {
	if r.ConsoleLease == "" {
		return true, time.Time{}, nil
	}
	lease := &coordinationv1.Lease{}
	if err := r.APIReader.Get(ctx, client.ObjectKey{Namespace: r.Settings.OperatorNamespace, Name: r.ConsoleLease}, lease); err != nil {
		return false, time.Time{}, client.IgnoreNotFound(err)
	}
	renewed, acquired := lease.Spec.RenewTime, lease.Spec.AcquireTime
	if renewed == nil || acquired == nil || now.Sub(renewed.Time).Abs() > consoleTimeout || acquired.Sub(now) > consoleTimeout {
		return false, time.Time{}, nil
	}
	return true, acquired.Time, nil
}

// ServerTime returns a function that asks the API server for its time: the creation time of an object that is not stored.
func ServerTime(c client.Client, namespace string) func(context.Context) (time.Time, error) {
	return func(ctx context.Context) (time.Time, error) {
		probe := &coordinationv1.Lease{ObjectMeta: metav1.ObjectMeta{Namespace: namespace, GenerateName: "clock-"}}
		if err := c.Create(ctx, probe, client.DryRunAll); err != nil {
			return time.Time{}, fmt.Errorf("time of the API server: %w", err)
		}
		return probe.CreationTimestamp.Time, nil
	}
}

// hour is how long an hour of a lifetime lasts.
func (r *Reconciler) hour() time.Duration {
	if r.LifetimeHour > 0 {
		return r.LifetimeHour
	}
	return time.Hour
}

// duration returns zero for an unset period. A period that a Duration cannot hold becomes the longest one.
func duration(p v1beta1.Period, hour time.Duration) (time.Duration, error) {
	if p == "" {
		return 0, nil
	}
	count, err := strconv.ParseInt(string(p[:len(p)-1]), 10, 64)
	if err != nil {
		return 0, fmt.Errorf("spec.lifetime: %w", err)
	}
	unit := hour
	if p[len(p)-1] == 'd' {
		unit = 24 * hour
	}
	return time.Duration(min(count, math.MaxInt64/int64(unit))) * unit, nil
}

func setExpiring(vc *v1beta1.VirtualCluster, message string) {
	setCondition(vc, v1beta1.ConditionExpiring, true, string(vc.Status.ExpiryReason), message)
}

// announceEnd records an event when the end comes near or moves, gets another reason, or is held back.
func (r *Reconciler) announceEnd(before, vc *v1beta1.VirtualCluster) {
	was := meta.FindStatusCondition(before.Status.Conditions, v1beta1.ConditionExpiring)
	is := meta.FindStatusCondition(vc.Status.Conditions, v1beta1.ConditionExpiring)
	if is != nil && (was == nil || was.Reason != is.Reason || was.Message != is.Message) {
		r.Events.Eventf(vc, nil, corev1.EventTypeWarning, v1beta1.ConditionExpiring, "Reconcile", "%s", is.Message)
	}
}
