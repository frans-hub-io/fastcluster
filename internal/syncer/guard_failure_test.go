// Copyright The FastCluster Authors.
// SPDX-License-Identifier: Apache-2.0

package syncer

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	coordinationv1 "k8s.io/api/coordination/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"

	"github.com/frans-hub-io/fastcluster/internal/names"
)

var errAway = errors.New("connection refused")

// outage makes every request to one side fail while it is on.
type outage struct{ on atomic.Bool }

func (o *outage) wrap(c client.WithWatch) client.WithWatch {
	fail := func() error {
		if o.on.Load() {
			return errAway
		}
		return nil
	}
	return interceptor.NewClient(c, interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			return errors.Join(fail(), c.Get(ctx, key, obj, opts...))
		},
		List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
			return errors.Join(fail(), c.List(ctx, list, opts...))
		},
		Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			if err := fail(); err != nil {
				return err
			}
			return c.Create(ctx, obj, opts...)
		},
		Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
			if err := fail(); err != nil {
				return err
			}
			return c.Update(ctx, obj, opts...)
		},
	})
}

func apiServerStarts(t *testing.T, s *stores, identity string) {
	t.Helper()
	lease := &coordinationv1.Lease{
		ObjectMeta: metav1.ObjectMeta{Namespace: "kube-system", Name: "apiserver-" + identity, Labels: map[string]string{"apiserver.kubernetes.io/identity": "kube-apiserver"}},
		Spec:       coordinationv1.LeaseSpec{HolderIdentity: &identity},
	}
	if err := s.virtual.Create(t.Context(), lease); err != nil {
		t.Fatal(err)
	}
}

// running is a syncer in a bubble of synctest, so that its minutes take no time.
type running struct {
	*Guard
	host, virtual outage
	stores        *stores
	ended         chan error
}

func startGuard(t *testing.T) *running {
	t.Helper()
	r := &running{stores: newStores("db"), ended: make(chan error, 1)}
	apiServerStarts(t, r.stores, "one")
	host, virtual := r.host.wrap(r.stores.host), r.virtual.wrap(r.stores.virtual)
	r.Guard = &Guard{Cluster: Cluster{Name: "a", UID: "uid"}, Host: Side{Client: host, Live: host}, Virtual: Side{Client: virtual, Live: virtual}}
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	go func() { r.ended <- r.Start(ctx) }()
	r.pass(time.Second)
	if !r.Writable() {
		t.Fatalf("control: the syncer works: paused %q", r.Paused())
	}
	return r
}

func (r *running) pass(d time.Duration) {
	time.Sleep(d)
	synctest.Wait()
}

func (r *running) wantEnd(t *testing.T, want error) {
	t.Helper()
	select {
	case err := <-r.ended:
		if !errors.Is(err, want) {
			t.Errorf("the syncer ended with %v, want %v", err, want)
		}
	default:
		t.Errorf("the syncer goes on, want %v", want)
	}
}

func (r *running) wantRunning(t *testing.T) {
	t.Helper()
	select {
	case err := <-r.ended:
		t.Fatalf("the syncer ended: %v", err)
	default:
	}
}

func (r *running) record(t *testing.T) map[string]string {
	t.Helper()
	state := &corev1.ConfigMap{}
	if err := r.stores.host.Get(t.Context(), client.ObjectKey{Namespace: names.SystemNamespace("a"), Name: names.StateConfigMap}, state); err != nil {
		t.Fatal(err)
	}
	return state.Data
}

// TestVirtualAPIAway is the restart of a virtual API server that the syncer notices.
func TestVirtualAPIAway(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := startGuard(t)
		r.virtual.on.Store(true)
		r.pass(2 * watchPeriod)
		if r.Writable() {
			t.Error("the syncer writes to the host while it cannot see the virtual cluster")
		}
		if err := r.Verify(t.Context()); err == nil {
			t.Error("a delete passes while the virtual API server is away")
		}
		r.pass(time.Hour)
		r.wantRunning(t)
		if r.Paused() != "" || r.record(t)[keyPaused] != "" {
			t.Error("an API server that is away is taken for an unknown database")
		}
		r.virtual.on.Store(false)
		r.pass(watchPeriod)
		r.wantEnd(t, ErrRestart)
		if r.Writable() {
			t.Error("the old process writes with its old caches")
		}
		next := r.stores.process(&breaker{n: -1})
		advance(t, next, 1)
		if !next.Writable() {
			t.Errorf("the next process is paused: %s", next.Paused())
		}
	})
}

// TestVirtualAPIReplaced is a restart so short that no request fails.
func TestVirtualAPIReplaced(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := startGuard(t)
		r.pass(time.Minute)
		r.wantRunning(t)
		apiServerStarts(t, r.stores, "two")
		r.pass(watchPeriod)
		r.wantEnd(t, ErrRestart)
	})
}

// TestHostAPIAway: the syncer keeps the record as it is and goes on when the host answers again.
func TestHostAPIAway(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := startGuard(t)
		r.pass(3 * time.Minute)
		before := r.record(t)
		r.host.on.Store(true)
		r.pass(10 * time.Minute)
		r.wantRunning(t)
		if err := r.Verify(t.Context()); err == nil {
			t.Error("a delete passes although the record on the host cannot be read")
		}
		if after := r.record(t); after[keyEpoch] != before[keyEpoch] || r.stores.epoch(t) != before[keyEpoch] {
			t.Errorf("record %v, virtual epoch %s, before %v", after, r.stores.epoch(t), before)
		}
		r.host.on.Store(false)
		r.pass(2 * watchPeriod)
		r.wantRunning(t)
		if err := r.Verify(t.Context()); err != nil || !r.Writable() {
			t.Errorf("the syncer does not go on: %v, paused %q", err, r.Paused())
		}
		if after := r.record(t); after[keyEpoch] == before[keyEpoch] {
			t.Errorf("the epoch stands still: %v", after)
		}
	})
}

// TestBothAway starts while nothing answers.
func TestBothAway(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := newStores("db")
		advance(t, s.process(&breaker{n: -1}), 3)
		apiServerStarts(t, s, "one")
		both := &outage{}
		both.on.Store(true)
		host, virtual := both.wrap(s.host), both.wrap(s.virtual)
		g := &Guard{Cluster: Cluster{Name: "a", UID: "uid"}, Host: Side{Client: host, Live: host}, Virtual: Side{Client: virtual, Live: virtual}}
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		go func() { _ = g.Start(ctx) }()
		time.Sleep(time.Hour)
		synctest.Wait()
		if g.Writable() || g.Paused() != "" {
			t.Errorf("writable %v, paused %q before anything was checked", g.Writable(), g.Paused())
		}
		both.on.Store(false)
		time.Sleep(2 * watchPeriod)
		synctest.Wait()
		if !g.Writable() {
			t.Errorf("paused %q", g.Paused())
		}
	})
}

func TestStartWaitsForTheHost(t *testing.T) {
	var asked atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if asked.Add(1) < 3 {
			http.Error(w, "starting", http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"kind":"APIGroupList","apiVersion":"v1","groups":[]}`))
	}))
	defer server.Close()
	if err := WaitHost(t.Context(), &rest.Config{Host: server.URL}); err != nil {
		t.Fatal(err)
	}
	if n := asked.Load(); n < 3 {
		t.Errorf("it did not wait: %d requests", n)
	}

	server.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	if err := WaitHost(ctx, &rest.Config{Host: server.URL}); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("without a host it returned %v", err)
	}
}

func TestStartSaysWhyItWaits(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var out strings.Builder
		ctx, cancel := context.WithTimeout(log.IntoContext(t.Context(), zap.New(zap.WriteTo(&out))), 150*time.Second)
		defer cancel()
		if err := retry(ctx, func(context.Context) error { return errAway }); !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("it returned %v", err)
		}
		if n := strings.Count(out.String(), errAway.Error()); n != 3 {
			t.Errorf("the reason is in the log %d times in 150 seconds, want 3: %s", n, out.String())
		}
	})
}
