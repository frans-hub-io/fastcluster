// Copyright The FastCluster Authors.
// SPDX-License-Identifier: Apache-2.0

package syncer

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"strconv"
	"sync/atomic"
	"time"

	coordinationv1 "k8s.io/api/coordination/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	"github.com/frans-hub-io/fastcluster/internal/names"
)

const (
	storeName   = names.StoreConfigMap
	keySystem   = "kubeSystemUID"
	keyEpoch    = "epoch"
	keyNext     = "next"
	keyPaused   = names.StatePaused
	bumpPeriod  = time.Minute
	watchPeriod = 5 * time.Second
)

// ErrRestart ends the process after the virtual API server was replaced. Its informers may serve a database that no
// longer exists, and only a new process starts with new ones.
var ErrRestart = errors.New("the virtual API server was restarted")

// Guard decides whether the syncer may write to the host. It compares a counter, the epoch, that is stored in the
// virtual database and on the host. A database that is empty, new or restored has another value.
type Guard struct {
	Cluster       Cluster
	Host, Virtual Side

	checked, healthy atomic.Bool
	// routesBlocked says that the routes of the virtual cluster cannot be watched.
	routesBlocked atomic.Bool
	paused        atomic.Pointer[string]
}

// Writable reports whether host writes are allowed, from memory.
func (g *Guard) Writable() bool {
	return g.checked.Load() && g.healthy.Load() && g.paused.Load() == nil
}

// Paused returns why the syncer stopped, or an empty string.
func (g *Guard) Paused() string {
	if reason := g.paused.Load(); reason != nil {
		return *reason
	}
	return ""
}

type record struct {
	host    *corev1.ConfigMap
	virtual *corev1.ConfigMap
	system  string
	// mismatch is empty when the database is the known one.
	mismatch string
	// fresh means that nothing was ever recorded and nothing of this cluster is on the host.
	fresh bool
}

// read compares both records. They are two requests, and the epoch may advance between them, in this process or in the
// one that led before. So a mismatch counts only when a second look finds one too.
func (g *Guard) read(ctx context.Context) (*record, error) {
	r, err := g.compare(ctx)
	if err != nil || r.mismatch == "" {
		return r, err
	}
	return g.compare(ctx)
}

// compare reads both records live.
func (g *Guard) compare(ctx context.Context) (*record, error) {
	r := &record{host: &corev1.ConfigMap{}, virtual: &corev1.ConfigMap{}}
	if err := g.Host.Live.Get(ctx, client.ObjectKey{Namespace: names.SystemNamespace(g.Cluster.Name), Name: names.StateConfigMap}, r.host); err != nil {
		return nil, fmt.Errorf("host record: %w", err)
	}
	system := &corev1.Namespace{}
	if err := g.Virtual.Live.Get(ctx, client.ObjectKey{Name: metav1.NamespaceSystem}, system); err != nil {
		return nil, err
	}
	r.system = string(system.UID)
	found, err := live(ctx, g.Virtual.Live, metav1.NamespaceSystem, storeName, r.virtual)
	if err != nil {
		return nil, err
	}
	if !found {
		r.virtual = nil
	}
	if r.host.Data[keyEpoch] == "" {
		empty, err := g.hostEmpty(ctx)
		if err != nil {
			return nil, err
		}
		if r.fresh = empty; !empty {
			r.mismatch = "the host has objects of this cluster, but no record of its database"
		}
		return r, nil
	}
	switch {
	case r.host.Data[keySystem] != r.system:
		r.mismatch = "the virtual database is a different one"
	case r.virtual == nil:
		r.mismatch = "the virtual database has no record of this cluster"
	case r.virtual.Data[keyEpoch] != r.host.Data[keyEpoch] && r.virtual.Data[keyEpoch] != r.host.Data[keyNext]:
		r.mismatch = "the virtual database is an older copy"
	}
	return r, nil
}

func (g *Guard) hostEmpty(ctx context.Context) (bool, error) {
	for _, list := range []client.ObjectList{&corev1.PodList{}, &corev1.ServiceList{}, &corev1.PersistentVolumeClaimList{}} {
		err := g.Host.Live.List(ctx, list, client.InNamespace(g.Cluster.workload()), client.MatchingLabels{names.LabelClusterUID: g.Cluster.UID}, client.Limit(1))
		if err != nil || meta.LenList(list) > 0 {
			return false, err
		}
	}
	return true, nil
}

// Verify is the check before every host delete.
func (g *Guard) Verify(ctx context.Context) error {
	if !g.Writable() {
		return errors.New("host writes are stopped")
	}
	r, err := g.read(ctx)
	if err != nil {
		return err
	}
	if r.fresh {
		return errors.New("the record of the database is missing")
	}
	if r.mismatch != "" {
		g.pause(ctx, r)
		return errors.New(r.mismatch)
	}
	return nil
}

// Advance checks the record and increases the epoch. A crash after any of the three writes leaves a valid record.
func (g *Guard) Advance(ctx context.Context) error {
	r, err := g.read(ctx)
	if err != nil {
		return err
	}
	if r.mismatch != "" {
		g.pause(ctx, r)
		g.checked.Store(true)
		return nil
	}
	current := 0
	if !r.fresh {
		if current, err = strconv.Atoi(r.virtual.Data[keyEpoch]); err != nil {
			return fmt.Errorf("epoch: %w", err)
		}
	}
	next := strconv.Itoa(current + 1)
	epoch := strconv.Itoa(current)
	if r.fresh {
		epoch = ""
	}
	if err := g.writeHost(ctx, r, epoch, next); err != nil {
		return err
	}
	if r.virtual == nil {
		r.virtual = &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: metav1.NamespaceSystem, Name: storeName}, Data: map[string]string{keyEpoch: next}}
		err = g.Virtual.Create(ctx, r.virtual)
	} else {
		r.virtual.Data = map[string]string{keyEpoch: next}
		err = g.Virtual.Update(ctx, r.virtual)
	}
	if err != nil {
		return err
	}
	if err := g.writeHost(ctx, r, next, next); err != nil {
		return err
	}
	if g.paused.Swap(nil) != nil {
		log.FromContext(ctx).Info("The record of the database is valid again, resuming")
	}
	pausedMetric.Set(0)
	epochMetric.Set(float64(current + 1))
	epochTimeMetric.SetToCurrentTime()
	g.checked.Store(true)
	return nil
}

func (g *Guard) writeHost(ctx context.Context, r *record, epoch, next string) error {
	if r.host.Data == nil {
		r.host.Data = map[string]string{}
	}
	maps.Copy(r.host.Data, map[string]string{keySystem: r.system, keyEpoch: epoch, keyNext: next})
	delete(r.host.Data, keyPaused)
	return g.Host.Update(urgent(ctx), r.host)
}

func (g *Guard) pause(ctx context.Context, r *record) {
	if g.paused.Swap(&r.mismatch) == nil {
		log.FromContext(ctx).Info("Host writes are paused until an administrator acts", "reason", r.mismatch)
	}
	pausedMetric.Set(1)
	if r.host.Data[keyPaused] == r.mismatch {
		return
	}
	if r.host.Data == nil {
		r.host.Data = map[string]string{}
	}
	r.host.Data[keyPaused] = r.mismatch
	if err := g.Host.Update(urgent(ctx), r.host); err != nil {
		log.FromContext(ctx).Error(err, "Cannot record the pause")
	}
}

// Start implements manager.Runnable. It runs only on the leader.
func (g *Guard) Start(ctx context.Context) error {
	known, err := g.identities(ctx)
	for err != nil || len(known) == 0 {
		if !sleep(ctx, watchPeriod) {
			return nil
		}
		known, err = g.identities(ctx)
	}
	g.healthy.Store(true)

	var nextBump time.Time
	for {
		if time.Now().After(nextBump) {
			if err := g.Advance(ctx); err != nil {
				log.FromContext(ctx).Error(err, "Cannot check the database")
			} else {
				nextBump = time.Now().Add(bumpPeriod)
				if err := g.report(ctx); err != nil {
					log.FromContext(ctx).Error(err, "Cannot report held objects and refused fields")
				}
			}
		}
		if !sleep(ctx, watchPeriod) {
			return nil
		}
		now, err := g.identities(ctx)
		if err != nil {
			g.healthy.Store(false)
			continue
		}
		if !g.healthy.Load() {
			return ErrRestart
		}
		for identity := range now {
			if !known[identity] {
				return ErrRestart
			}
		}
	}
}

// identities returns the identity that each kube-apiserver process chooses at its start.
func (g *Guard) identities(ctx context.Context) (map[string]bool, error) {
	ctx, cancel := context.WithTimeout(ctx, watchPeriod)
	defer cancel()
	leases := &coordinationv1.LeaseList{}
	if err := g.Virtual.Live.List(ctx, leases, client.InNamespace(metav1.NamespaceSystem),
		client.MatchingLabels{"apiserver.kubernetes.io/identity": "kube-apiserver"}); err != nil {
		return nil, err
	}
	out := map[string]bool{}
	for _, lease := range leases.Items {
		if lease.Spec.HolderIdentity != nil {
			out[*lease.Spec.HolderIdentity] = true
		}
	}
	return out, nil
}

func sleep(ctx context.Context, d time.Duration) bool {
	select {
	case <-ctx.Done():
		return false
	case <-time.After(d):
		return true
	}
}

// mayDelete is the gate before a host object is deleted: the known database, and a live virtual object with the recorded
// UID for which wanted holds. current receives the live object.
func (g *Guard) mayDelete(ctx context.Context, host, virtual, current client.Object, wanted func() bool) error {
	if err := g.Verify(ctx); err != nil {
		return err
	}
	found, err := live(ctx, g.Virtual.Live, virtual.GetNamespace(), virtual.GetName(), current)
	switch {
	case err != nil:
		return err
	case !found || current.GetUID() != virtual.GetUID() || !wanted():
		return fmt.Errorf("%s/%s changed in the virtual cluster", virtual.GetNamespace(), virtual.GetName())
	case current.GetUID() == "" || !g.Cluster.matches(host, current):
		return errors.New("the host object does not belong to the virtual object")
	}
	return nil
}
