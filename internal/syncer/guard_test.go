// Copyright The FastCluster Authors.
// SPDX-License-Identifier: Apache-2.0

package syncer

import (
	"context"
	"errors"
	"testing"

	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/frans-hub-io/fastcluster/internal/names"
	"github.com/frans-hub-io/fastcluster/internal/translate"
)

var errCrash = errors.New("crash")

// breaker fails every write after the first n. A negative n never fails.
type breaker struct{ n int }

func (b *breaker) wrap(c client.WithWatch) client.WithWatch {
	fail := func() error {
		if b.n == 0 {
			return errCrash
		}
		b.n--
		return nil
	}
	return interceptor.NewClient(c, interceptor.Funcs{
		Create: func(ctx context.Context, c client.WithWatch, o client.Object, opts ...client.CreateOption) error {
			if err := fail(); err != nil {
				return err
			}
			return c.Create(ctx, o, opts...)
		},
		Update: func(ctx context.Context, c client.WithWatch, o client.Object, opts ...client.UpdateOption) error {
			if err := fail(); err != nil {
				return err
			}
			return c.Update(ctx, o, opts...)
		},
	})
}

type stores struct{ host, virtual client.WithWatch }

func newStores(system string) *stores {
	return &stores{
		host:    fake.NewClientBuilder().WithObjects(&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: names.SystemNamespace("a"), Name: names.StateConfigMap}}).Build(),
		virtual: database(system, ""),
	}
}

func database(system, epoch string) client.WithWatch {
	b := fake.NewClientBuilder().WithObjects(&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "kube-system", UID: types.UID(system)}})
	if epoch != "" {
		b = b.WithObjects(&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: "kube-system", Name: storeName}, Data: map[string]string{keyEpoch: epoch}})
	}
	return b.Build()
}

// process is a new syncer process over the same stores.
func (s *stores) process(b *breaker) *Guard {
	g := &Guard{
		Cluster: Cluster{Name: "a", UID: "uid"},
		Host:    Side{Client: b.wrap(s.host), Live: s.host},
		Virtual: Side{Client: b.wrap(s.virtual), Live: s.virtual},
	}
	g.healthy.Store(true)
	return g
}

func (s *stores) epoch(t *testing.T) string {
	t.Helper()
	c := &corev1.ConfigMap{}
	if err := s.virtual.Get(t.Context(), client.ObjectKey{Namespace: "kube-system", Name: storeName}, c); err != nil {
		t.Fatal(err)
	}
	return c.Data[keyEpoch]
}

func advance(t *testing.T, g *Guard, times int) {
	t.Helper()
	for range times {
		if err := g.Advance(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
}

func TestEpochSurvivesACrashAfterEveryWrite(t *testing.T) {
	for writes := range 12 {
		s := newStores("db")
		b := &breaker{n: writes}
		g := s.process(b)
		var err error
		for err == nil {
			err = g.Advance(t.Context())
		}
		if !errors.Is(err, errCrash) {
			t.Fatal(err)
		}
		next := s.process(&breaker{n: -1})
		advance(t, next, 2)
		if !next.Writable() {
			t.Errorf("paused after a crash behind write %d: %s", writes, next.Paused())
		}
		if err := next.Verify(t.Context()); err != nil {
			t.Errorf("write %d: %v", writes, err)
		}
	}
}

// TestVerifyWhileTheEpochAdvances lets the epoch advance between the two reads of Verify, and stops it after each write.
func TestVerifyWhileTheEpochAdvances(t *testing.T) {
	for writes := 1; writes <= 3; writes++ {
		s := newStores("db")
		advance(t, s.process(&breaker{n: -1}), 2)
		g, other := s.process(&breaker{n: -1}), s.process(&breaker{n: writes})
		g.checked.Store(true)
		reads := 0
		g.Virtual.Live = interceptor.NewClient(s.virtual, interceptor.Funcs{
			Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if _, ok := obj.(*corev1.Namespace); ok {
					if reads++; reads == 1 {
						_ = other.Advance(ctx)
					}
				}
				return c.Get(ctx, key, obj, opts...)
			},
		})
		if err := g.Verify(t.Context()); err != nil || g.Paused() != "" {
			t.Errorf("after write %d: %v, paused %q", writes, err, g.Paused())
		}
		if writes > 1 && reads != 2 {
			t.Errorf("after write %d: %d reads, the test does not hit the window", writes, reads)
		}
	}
}

func TestOtherDatabasePauses(t *testing.T) {
	for name, replace := range map[string]func(epoch string) client.WithWatch{
		"empty database":                   func(string) client.WithWatch { return database("other", "") },
		"other database with equal epoch":  func(epoch string) client.WithWatch { return database("other", epoch) },
		"same database, record is missing": func(string) client.WithWatch { return database("db", "") },
		"old copy":                         func(string) client.WithWatch { return database("db", "2") },
		"copy from the future":             func(string) client.WithWatch { return database("db", "900") },
	} {
		t.Run(name, func(t *testing.T) {
			s := newStores("db")
			advance(t, s.process(&breaker{n: -1}), 5)
			good := s.virtual
			s.virtual = replace(s.epoch(t))

			// Under a running process: the gate must notice before the next bump.
			running := s.process(&breaker{n: -1})
			running.checked.Store(true)
			if err := running.Verify(t.Context()); err == nil || running.Writable() {
				t.Error("the gate let a delete through")
			}
			fresh := s.process(&breaker{n: -1})
			advance(t, fresh, 1)
			if fresh.Writable() {
				t.Error("a new process did not pause")
			}
			record := &corev1.ConfigMap{}
			if err := s.host.Get(t.Context(), client.ObjectKey{Namespace: names.SystemNamespace("a"), Name: names.StateConfigMap}, record); err != nil {
				t.Fatal(err)
			}
			if record.Data[keyPaused] == "" || record.Data[keyEpoch] != "5" {
				t.Errorf("record %v", record.Data)
			}
			s.virtual = good
			back := s.process(&breaker{n: -1})
			advance(t, back, 1)
			if !back.Writable() {
				t.Errorf("the right database is refused: %s", back.Paused())
			}
		})
	}
}

func TestMissingHostRecordWithExistingPodsPauses(t *testing.T) {
	s := newStores("db")
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: names.WorkloadNamespace("a"), Name: "p", Labels: map[string]string{names.LabelClusterUID: "uid"}}}
	if err := s.host.Create(t.Context(), pod); err != nil {
		t.Fatal(err)
	}
	g := s.process(&breaker{n: -1})
	advance(t, g, 1)
	if g.Writable() {
		t.Error("adopted a host namespace with Pods for an unknown database")
	}
}

// TestHeldObjectsAreReportedWithoutRefusedFields has a virtual API server that does not list network policies.
func TestHeldObjectsAreReportedWithoutRefusedFields(t *testing.T) {
	s := newStores("one")
	g := s.process(&breaker{n: -1})
	advance(t, g, 1)
	record := func() map[string]string {
		state := &corev1.ConfigMap{}
		if err := s.host.Get(t.Context(), client.ObjectKey{Namespace: names.SystemNamespace("a"), Name: names.StateConfigMap}, state); err != nil {
			t.Fatal(err)
		}
		return state.Data
	}
	allowance := &networkingv1.NetworkPolicy{ObjectMeta: metav1.ObjectMeta{Namespace: g.Cluster.workload(), Name: names.EgressPolicy}}
	if err := s.host.Create(t.Context(), allowance); err != nil {
		t.Fatal(err)
	}
	bad := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: "shop", Name: "bad"}, Spec: podSpec(hostNetwork)}
	if err := s.virtual.Create(t.Context(), bad); err != nil {
		t.Fatal(err)
	}
	if err := g.report(t.Context()); err != nil || record()[names.StateRefused] == "" {
		t.Fatalf("%v, %v", err, record())
	}

	lost := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: g.Cluster.workload(), Name: "lost", Annotations: map[string]string{
		translate.AnnotationNamespace: "shop", translate.AnnotationName: "lost", translate.AnnotationUID: "u",
	}}}
	if err := s.host.Create(t.Context(), lost); err != nil {
		t.Fatal(err)
	}
	g.Virtual.Client = interceptor.NewClient(s.virtual, interceptor.Funcs{
		List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
			if _, ok := list.(*networkingv1.NetworkPolicyList); ok {
				return errCrash
			}
			return c.List(ctx, list, opts...)
		},
	})
	if err := g.report(t.Context()); !errors.Is(err, errCrash) {
		t.Errorf("the failure is hidden: %v", err)
	}
	if got := record(); got[names.StateHeldCount] != "1" || got[names.StateRefused] == "" {
		t.Errorf("record %v", got)
	}
}
