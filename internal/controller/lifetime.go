// Copyright The FastCluster Authors.
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"fmt"
	"strconv"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/frans-hub-io/fastcluster/api/v1alpha1"
)

const expiryWarning = 7 * 24 * time.Hour

// lifetime deletes a cluster whose time is over and reports whether it did. Otherwise it sets the end in the status and
// returns when to look again, or zero.
func (r *Reconciler) lifetime(ctx context.Context, vc *v1alpha1.VirtualCluster, now time.Time) (ended bool, next time.Duration, err error) {
	expiresAt, err := expiry(vc)
	if err != nil {
		return false, 0, reconcile.TerminalError(err)
	}
	if expiresAt != nil && !now.Before(expiresAt.Time) {
		log.FromContext(ctx).Info("Deleting an expired virtual cluster", "expiresAt", expiresAt)
		r.Events.Eventf(vc, nil, corev1.EventTypeNormal, "Expired", "Delete", "the time to live is over")
		return true, 0, client.IgnoreNotFound(r.Delete(ctx, vc, client.Preconditions{UID: &vc.UID}))
	}
	vc.Status.ExpiresAt = expiresAt
	setExpiring(vc, now)
	if expiresAt != nil {
		next = expiresAt.Sub(now)
	}
	return false, next, nil
}

func expiry(vc *v1alpha1.VirtualCluster) (*metav1.Time, error) {
	ttl := vc.Spec.TTL
	if ttl == "" {
		return nil, nil
	}
	count, err := strconv.Atoi(ttl[:len(ttl)-1])
	if err != nil {
		return nil, fmt.Errorf("spec.ttl: %w", err)
	}
	unit := time.Hour
	if ttl[len(ttl)-1] == 'd' {
		unit = 24 * time.Hour
	}
	return new(metav1.NewTime(vc.CreationTimestamp.Add(time.Duration(count) * unit))), nil
}

func setExpiring(vc *v1alpha1.VirtualCluster, now time.Time) {
	if vc.Status.ExpiresAt == nil || vc.Status.ExpiresAt.Sub(now) > expiryWarning {
		meta.RemoveStatusCondition(&vc.Status.Conditions, v1alpha1.ConditionExpiring)
		return
	}
	setCondition(vc, v1alpha1.ConditionExpiring, true, "TTL", "the virtual cluster will be deleted at "+vc.Status.ExpiresAt.UTC().Format(time.RFC3339))
}
