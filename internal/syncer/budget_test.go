// Copyright The FastCluster Authors.
// SPDX-License-Identifier: Apache-2.0

package syncer

import (
	"bytes"
	"context"
	"crypto/rand"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/frans-hub-io/fastcluster/internal/translate"
)

// writeAll plays objects that are copied as often as they may be, and returns the bytes that reached the host.
func writeAll(b *Budget, sizes map[string]int, start time.Time, long time.Duration) map[string]int {
	written := map[string]int{}
	for now := start; now.Before(start.Add(long)); now = now.Add(100 * time.Millisecond) {
		for key, size := range sizes {
			if b.wait(key, size, now) == 0 {
				written[key] += size
			}
		}
	}
	return written
}

func TestBudget(t *testing.T) {
	const mib = 1 << 20
	start := time.Now()

	// Ten minutes are the longest time between two compactions of the host.
	sizes := map[string]int{"small": 10}
	for i := range 8 {
		sizes[fmt.Sprintf("big-%d", i)] = mib - writeUnit
	}
	total := 0
	written := writeAll(newBudget(writeRate, writeBurst), sizes, start, 10*time.Minute)
	for _, n := range written {
		total += n
	}
	if most := writeBurst + 600*writeRate; total > most || total < most/2 {
		t.Errorf("%d MiB in ten minutes, want at most %d and not much less", total/mib, most/mib)
	}
	for key := range sizes {
		if key != "small" && written[key] < 5*mib {
			t.Errorf("%s got only %d MiB of %d", key, written[key]/mib, total/mib)
		}
	}
	if written["small"] < 50 {
		t.Errorf("the small one was written %d times beside busy ones", written["small"]/10)
	}

	// A very large installation goes at once.
	b := newBudget(writeRate, writeBurst)
	for i := range 1500 {
		if wait := b.wait(fmt.Sprint(i), 15<<10, start); wait > 0 {
			t.Fatalf("Secret %d waits %s", i, wait)
		}
	}

	b = newBudget(1000*writeUnit, mib)
	if b.wait("first", mib-1, start) != 0 {
		t.Fatal("the burst is not there")
	}
	turn := b.wait("x", 1, start)
	if turn <= 0 {
		t.Fatal("no wait after the burst")
	}
	if again := b.wait("x", 1, start.Add(turn/2)); again <= 0 || again >= turn {
		t.Errorf("asked again half way: %s of %s", again, turn)
	}
	if b.left("x", start) != turn || b.left("y", start) != 0 {
		t.Error("left does not say how long the turn is away")
	}
	due := start.Add(turn)
	if b.wait("x", 1, due) != 0 {
		t.Error("the turn does not come")
	}
	b.failed("x", 1, due)
	if b.wait("x", 1, due) != 0 {
		t.Error("a write that failed pays again")
	}
	if b.wait("x", 1, due) <= 0 {
		t.Error("two Pods write with one turn")
	}
	b.failed("y", 1, due)
	if b.wait("y", 500*writeUnit, due) <= 0 {
		t.Error("a small version pays for a large one")
	}
	b = NewBudget()
	if b.wait("shared", 1, start) != 0 || b.wait("shared", 1, start.Add(-time.Millisecond)) != 0 {
		t.Error("two Pods at the same moment meet the limit")
	}

	// A write that does not wait pays each time. A turn that is given out stays, and the next ones are later by the debt.
	b = newBudget(writeUnit, writeUnit)
	b.wait("first", 1, start)
	turn = b.wait("x", 1, start)
	for range 10 {
		b.charge(writeUnit, start)
	}
	if b.left("x", start) != turn {
		t.Error("a debt moves a turn that is given out")
	}
	if wait := b.wait("y", 1, start); wait != turn+11*time.Second {
		t.Errorf("behind ten urgent writes the next turn is in %s", wait)
	}
	b = newBudget(writeUnit, writeUnit)
	b.wait("first", 1, start)
	for range 100 {
		b.wait("late", 1, start.Add(time.Second))
		b.charge(1, start)
	}
	if wait := b.wait("next", 1, start.Add(time.Second)); wait <= time.Second {
		t.Error("a write that was slow gives the time back")
	}
	for i := range maxTurns + 10 {
		b.wait(fmt.Sprint(i), 1, start)
	}
	if len(b.turns) > maxTurns {
		t.Errorf("%d turns are remembered", len(b.turns))
	}

	b = NewBudget()
	b.failed("x", 1, start)
	b.wait("late", 1, start.Add(time.Hour))
	if _, kept := b.turns["x"]; kept {
		t.Error("a turn that nobody took is remembered for ever")
	}
}

// TestTokensOfARunningPodDoNotWait: a Pod keeps valid tokens while other copies wait.
func TestTokensOfARunningPodDoNotWait(t *testing.T) {
	w := newWorld(t)
	w.limit = newBudget(1<<10, 1<<20)
	w.start()
	w.pod("web", func(p *corev1.Pod) {
		p.Spec.ServiceAccountName = "default"
		p.Spec.Volumes = []corev1.Volume{{Name: "token", VolumeSource: corev1.VolumeSource{Projected: &corev1.ProjectedVolumeSource{
			Sources: []corev1.VolumeProjection{{ServiceAccountToken: &corev1.ServiceAccountTokenProjection{Path: "t", ExpirationSeconds: new(int64(600))}}},
		}}}}
	})
	w.run("web")
	pods := w.sweeper.Pods
	pods.budget.wait("other", 1<<20, time.Now())
	virtual, host := w.virtualPod("web"), w.hostPod("web")
	pod, _, problems := translate.TranslateRunning(virtual, pods.Cluster.options())
	if len(problems) > 0 {
		t.Fatal(problems)
	}
	name := client.ObjectKey{Namespace: w.workload(), Name: translate.TokenSecretName(host.Name)}
	before, after := &corev1.Secret{}, &corev1.Secret{}
	w.must(w.host.Get(t.Context(), name, before))
	w.must(w.host.Patch(t.Context(), before.DeepCopy(), client.RawPatch(types.MergePatchType, []byte(`{"metadata":{"annotations":{"`+AnnotationRenewAt+`":"2020-01-01T00:00:00Z"}}}`))))
	pods.renew.Delete(virtual.UID)
	_, err := pods.writeTokens(t.Context(), virtual, pod, host)
	w.must(err)
	w.must(w.host.Get(t.Context(), name, after))
	if equality.Semantic.DeepEqual(before.Data, after.Data) {
		t.Error("the tokens were not renewed")
	}
}

func (w *world) secretPod(name string, secrets ...string) {
	w.Helper()
	w.pod(name, func(p *corev1.Pod) {
		for _, secret := range secrets {
			p.Spec.Volumes = append(p.Spec.Volumes, corev1.Volume{Name: secret, VolumeSource: corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{SecretName: secret}}})
		}
	})
}

func (w *world) secret(name string, data []byte) {
	w.Helper()
	w.must(w.virtual.Create(w.Context(), &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: w.namespace, Name: name}, Data: map[string][]byte{"k": data}}))
}

func (w *world) hostSecret(name string) []byte {
	s := &corev1.Secret{}
	if w.host.Get(context.Background(), client.ObjectKey{Namespace: w.workload(), Name: translate.HostName(w.namespace, name)}, s) != nil {
		return nil
	}
	return s.Data["k"]
}

func random(n int) []byte {
	data := make([]byte, n)
	_, _ = rand.Read(data)
	return data
}

// countCopies adds up the size of the copies that the syncer writes to the host.
func (w *world) countCopies() *atomic.Int64 {
	var total atomic.Int64
	count := func(_ string, obj client.Object, host bool) error {
		if s, ok := obj.(*corev1.Secret); ok && host {
			total.Add(int64(s.Size()))
		}
		return nil
	}
	w.fault.Store(&count)
	return &total
}

// TestBusySecretsAreCopiedAtALimitedRate: Secrets that change all the time write no more than the limit to the host, do not
// hold up another one, and are there in their last version in the end.
func TestBusySecretsAreCopiedAtALimitedRate(t *testing.T) {
	w := newWorld(t)
	const perSecond, burst, size = 200 << 10, 1 << 20, 100 << 10
	w.limit = newBudget(perSecond, burst)
	written := w.countCopies()
	w.start()
	began := time.Now()
	const busy = 3
	for i := range busy {
		w.secret(fmt.Sprintf("busy-%d", i), random(size))
		w.secretPod(fmt.Sprintf("busy-%d", i), fmt.Sprintf("busy-%d", i))
	}
	last := make([][]byte, busy)
	ctx, stop := context.WithCancel(t.Context())
	var group sync.WaitGroup
	for i := range busy {
		group.Go(func() {
			key := client.ObjectKey{Namespace: w.namespace, Name: fmt.Sprintf("busy-%d", i)}
			for ctx.Err() == nil {
				s, data := &corev1.Secret{}, random(size)
				if w.virtual.Get(t.Context(), key, s) != nil {
					continue
				}
				s.Data = map[string][]byte{"k": data}
				if w.virtual.Update(t.Context(), s) == nil {
					last[i] = data
				}
				time.Sleep(10 * time.Millisecond)
			}
		})
	}
	w.eventually("an Event about the delay", func() bool { return w.hasEvent(reasonDelayed, "written later") })
	w.secret("quiet", []byte("quiet"))
	w.secretPod("quiet", "quiet", "busy-0", "busy-1", "busy-2")
	w.eventually("the copy of another Secret", func() bool { return string(w.hostSecret("quiet")) == "quiet" })
	w.eventually("the Pod that uses it", func() bool { return w.hostPod("quiet") != nil })
	time.Sleep(time.Until(began.Add(8 * time.Second)))
	bytesWritten, elapsed := written.Load(), time.Since(began).Seconds()
	stop()
	group.Wait()
	if most := burst + elapsed*perSecond + size; float64(bytesWritten) > most {
		t.Errorf("%d KiB in %.0f s, want at most %.0f", bytesWritten>>10, elapsed, most/1024)
	}
	if bytesWritten < burst {
		t.Errorf("only %d KiB were written", bytesWritten>>10)
	}
	w.eventually("the last versions", func() bool {
		for i := range busy {
			if !bytes.Equal(w.hostSecret(fmt.Sprintf("busy-%d", i)), last[i]) {
				return false
			}
		}
		return true
	})
}

// TestOrdinaryUseDoesNotMeetTheLimit: many Secrets at the start of a cluster, a renewal of all of them, and a syncer that
// starts again.
func TestOrdinaryUseDoesNotMeetTheLimit(t *testing.T) {
	w := newWorld(t)
	written := w.countCopies()
	w.start()
	const pods, each = 5, 40
	names := func(pod int) (out []string) {
		for i := range each {
			out = append(out, fmt.Sprintf("s-%d-%d", pod, i))
		}
		return out
	}
	for p := range pods {
		for _, name := range names(p) {
			w.secret(name, random(20<<10))
		}
		w.secretPod(fmt.Sprintf("p-%d", p), names(p)...)
	}
	w.within(60*time.Second, "all Pods", func() bool {
		for p := range pods {
			if w.hostPod(fmt.Sprintf("p-%d", p)) == nil {
				return false
			}
		}
		return true
	})
	w.stop()
	before := written.Load()
	w.start()
	w.secret("renewed", []byte("x"))
	w.secretPod("after", "renewed", "s-0-0")
	w.eventually("a Pod after the restart", func() bool { return w.hostPod("after") != nil })
	if again := written.Load() - before; again > 20<<10 {
		t.Errorf("the restart wrote %d KiB of copies", again>>10)
	}
	for p := range pods {
		for _, name := range names(p) {
			s := &corev1.Secret{}
			w.must(w.virtual.Get(t.Context(), client.ObjectKey{Namespace: w.namespace, Name: name}, s))
			s.Data["k"] = []byte(strings.Repeat("renewed", 100))
			w.must(w.virtual.Update(t.Context(), s))
		}
	}
	w.eventually("the renewed copies", func() bool { return strings.HasPrefix(string(w.hostSecret("s-4-39")), "renewed") })
	if w.hasEvent(reasonDelayed, "") {
		t.Error("ordinary use met the limit")
	}
}
