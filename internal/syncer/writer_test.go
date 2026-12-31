// Copyright The FastCluster Authors.
// SPDX-License-Identifier: Apache-2.0

package syncer

import (
	"context"
	"encoding/base64"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	networkingv1 "k8s.io/api/networking/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/frans-hub-io/fastcluster/internal/names"
	"github.com/frans-hub-io/fastcluster/internal/translate"
)

// countWrites adds up the size of everything that the syncer writes to the host.
func (w *world) countWrites() *atomic.Int64 {
	var total atomic.Int64
	w.refuse(func(_ string, obj client.Object, host bool) error {
		if host { // Deletions too: the host stores a Pod again when it begins to stop.
			total.Add(int64(sizeOf(obj)))
		}
		return nil
	})
	return &total
}

// indebted makes every write that waits do so for a time.
func (w *world) indebted(long time.Duration) {
	b := w.limit
	now := time.Now()
	b.mu.Lock()
	defer b.mu.Unlock()
	b.limiter.ReserveN(now, int(b.limiter.TokensAt(now)))
	for left := int(float64(b.limiter.Limit()) * long.Seconds()); left > 0; left -= b.limiter.Burst() {
		b.limiter.ReserveN(now, min(left, b.limiter.Burst()))
	}
}

// growing is a host that adds something to every object.
type growing struct {
	client.Client
	added string
}

func (g growing) Create(_ context.Context, obj client.Object, _ ...client.CreateOption) error {
	obj.SetAnnotations(map[string]string{"added": g.added})
	return nil
}

func (g growing) Delete(context.Context, client.Object, ...client.DeleteOption) error { return nil }

// TestEveryWritePays: a write that does not wait, a delete, and what the host adds to an object make the others wait.
func TestEveryWritePays(t *testing.T) {
	object := func(name string) client.Object {
		return &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: name}, Data: map[string][]byte{"k": make([]byte, 60<<10)}}
	}
	ctx := t.Context()
	for name, write := range map[string]func(w writer) error{
		"urgent":        func(w writer) error { return w.Create(urgent(ctx), object("a")) },
		"delete":        func(w writer) error { return w.Delete(ctx, object("a")) },
		"what is added": func(w writer) error { return w.Create(ctx, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "a"}}) },
	} {
		w := writer{growing{added: strings.Repeat("x", 60<<10)}, newBudget(writeUnit, 100<<10)}
		if err := w.Create(ctx, object("first")); err != nil {
			t.Errorf("%s: the burst is not there: %v", name, err)
		}
		w = writer{w.Client, newBudget(writeUnit, 100<<10)}
		if err := write(w); err != nil {
			t.Errorf("%s: %v", name, err)
		}
		if err := w.Create(ctx, object("next")); !isDelayed(err) {
			t.Errorf("%s was free: %v", name, err)
		}
		if err := write(w); err != nil && name != "what is added" {
			t.Errorf("%s waits: %v", name, err)
		}
	}
}

// TestEveryKindWaitsForItsTurn creates one object of each kind while the limit is reached.
func TestEveryKindWaitsForItsTurn(t *testing.T) {
	w := routedWorld(t)
	w.limit = newBudget(512<<10, 1<<20)
	w.serve()
	w.routeKind()
	w.pod("db", nil)
	w.run("db")
	w.must(w.virtual.Create(t.Context(), w.service("web", nil)))
	w.confirmed("web")
	w.must(w.virtual.Create(t.Context(), w.service("ext", func(s *corev1.Service) { s.Spec.Selector = nil })))
	w.confirmed("ext")

	const long = 6 * time.Second
	w.indebted(long)
	start, before := time.Now(), len(w.hostWrites(""))
	w.secret("s", []byte("x"))
	w.must(w.virtual.Create(t.Context(), &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: w.namespace, Name: "c"}, Data: map[string]string{"k": "x"}}))
	w.pod("uses", func(p *corev1.Pod) {
		p.Spec.Volumes = []corev1.Volume{
			{Name: "s", VolumeSource: corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{SecretName: "s"}}},
			{Name: "c", VolumeSource: corev1.VolumeSource{ConfigMap: &corev1.ConfigMapVolumeSource{LocalObjectReference: corev1.LocalObjectReference{Name: "c"}}}},
		}
	})
	w.claim("data", nil)
	w.policy("p", networkingv1.NetworkPolicySpec{PodSelector: metav1.LabelSelector{MatchLabels: map[string]string{"app": "other"}}, Ingress: []networkingv1.NetworkPolicyIngressRule{{}}})
	w.must(w.virtual.Create(t.Context(), w.slice("ext")))
	w.must(w.virtual.Create(t.Context(), route(w.namespace, "web", w.hostname("web"))))
	service := make(chan time.Duration, 1)
	go func() {
		// The client asks again when the answer says.
		if err := w.virtual.Create(context.Background(), w.service("late", nil)); err != nil {
			t.Errorf("a Service that had to wait: %v", err)
		}
		service <- time.Since(start)
	}()

	time.Sleep(time.Until(start.Add(long - 2*time.Second)))
	for _, write := range w.hostWrites("")[before:] {
		if !strings.HasPrefix(write, "update *v1.ConfigMap") { // The record of the database.
			t.Errorf("did not wait: %s", write)
		}
	}
	w.eventually("Events about the delay", func() bool {
		list := &corev1.EventList{}
		_ = w.virtual.List(context.Background(), list, client.InNamespace(w.namespace))
		seen := map[string]bool{}
		for _, e := range list.Items {
			if e.Reason == reasonDelayed {
				seen[e.InvolvedObject.Kind] = true
			}
		}
		return seen["Pod"] && seen["PersistentVolumeClaim"] && seen["NetworkPolicy"] && seen["EndpointSlice"] && seen["HTTPRoute"]
	})
	for name, there := range map[string]func() bool{
		"Pod":           func() bool { return w.hostPod("uses") != nil },
		"Secret":        func() bool { return w.hostSecret("s") != nil },
		"ConfigMap":     func() bool { return w.onHost("c", &corev1.ConfigMap{}) },
		"claim":         func() bool { return w.hostClaim("data") != nil },
		"NetworkPolicy": func() bool { return w.onHost("p", &networkingv1.NetworkPolicy{}) },
		"EndpointSlice": func() bool { return w.onHost("ext-1", &discoveryv1.EndpointSlice{}) },
		"HTTPRoute":     func() bool { return w.hostRoute("web") != nil },
	} {
		w.eventually(name+" on the host", there)
	}
	w.indebted(long / 2)
	accepted := time.Now()
	w.acceptRoute("web", metav1.ConditionTrue)
	w.eventually("the policy for the Gateway", func() bool { return w.opened() > 0 })
	if waited := time.Since(accepted); waited < long/2-time.Second {
		t.Errorf("the policy for the Gateway was there after %s", waited)
	}
	if waited := <-service; waited < long-time.Second {
		t.Errorf("the Service was created after %s", waited)
	}
	w.confirmed("late")
	for _, verb := range []string{"create *v1.Pod", "create *v1.Secret", "create *v1.ConfigMap", "create *v1.PersistentVolumeClaim", "create *v1.NetworkPolicy", "create *v1.EndpointSlice", "create *v1.HTTPRoute", "create *v1.Service"} {
		if len(w.hostWrites(verb)) == 0 {
			t.Errorf("the test has not seen %q", verb)
		}
	}
}

// TestWhatDoesNotWait: closing, deletion and the record of the database go on while the limit is reached.
func TestWhatDoesNotWait(t *testing.T) {
	w := newWorld(t)
	w.limit = newBudget(512<<10, 1<<20)
	w.start()
	w.pod("web", nil)
	w.run("web")
	w.pod("old", nil)
	w.run("old")
	open := w.policy("open", networkingv1.NetworkPolicySpec{PodSelector: metav1.LabelSelector{MatchLabels: map[string]string{"app": "other"}}, Ingress: []networkingv1.NetworkPolicyIngressRule{{}}})
	rules := func(name string) int {
		host := &networkingv1.NetworkPolicy{}
		if !w.onHost(name, host) {
			return -1
		}
		return len(host.Spec.Ingress)
	}
	w.eventually("the policy", func() bool { return rules("open") > 0 })

	const long = 8 * time.Second
	w.indebted(long)
	start := time.Now()
	w.closeAll()
	w.must(w.virtual.Delete(t.Context(), w.virtualPod("old")))
	before := open.DeepCopy()
	open.Spec.Ingress = []networkingv1.NetworkPolicyIngressRule{{From: []networkingv1.NetworkPolicyPeer{{PodSelector: &metav1.LabelSelector{}}}}}
	w.must(w.virtual.Patch(t.Context(), open, client.MergeFrom(before)))
	label := w.virtualPod("web")
	labelled := label.DeepCopy()
	labelled.Labels["tier"] = "front"
	w.must(w.virtual.Patch(t.Context(), labelled, client.MergeFrom(label)))
	w.eventually("the Pod is closed", func() bool { return w.isolated("web") })
	w.eventually("the old rules are gone", func() bool { return rules("open") == 0 })
	w.eventually("the Pod is being deleted", func() bool { p := w.hostPod("old"); return p == nil || !p.DeletionTimestamp.IsZero() })
	w.must(w.sweeper.Pods.Guard.Advance(t.Context()))
	if waited := time.Since(start); waited > long-2*time.Second {
		t.Errorf("all of it took %s", waited)
	}
	if w.hostPod("web").Labels[translate.LabelKey("tier")] != "" {
		t.Error("the label of the developer did not wait")
	}
	w.eventually("the new rules", func() bool { return rules("open") > 0 })
	w.eventually("the label", func() bool { return w.hostPod("web").Labels[translate.LabelKey("tier")] == "front" })
	w.kubeletStop("old")

	// Opening waits, so closing cannot be repeated without it.
	w.indebted(long)
	w.must(w.virtual.Delete(t.Context(), &networkingv1.NetworkPolicy{ObjectMeta: metav1.ObjectMeta{Namespace: w.namespace, Name: "close"}}))
	time.Sleep(long / 2)
	if !w.isolated("web") {
		t.Error("a Pod was opened without a turn")
	}
	w.eventually("the Pod is open", func() bool { return !w.isolated("web") })
}

// TestBusyPodsWriteAtALimitedRate: Pods as large as they may be, whose labels change all the time.
func TestBusyPodsWriteAtALimitedRate(t *testing.T) {
	w := newWorld(t)
	// Slow enough that a busy machine with the race detector reaches it.
	const perSecond, burst, busy = 256 << 10, 3 << 19, 8
	w.limit = newBudget(perSecond, burst)
	written := w.countWrites()
	w.start()
	began := time.Now()
	text := base64.StdEncoding.EncodeToString(random(90 << 10))
	for i := range busy {
		w.pod(fmt.Sprintf("busy-%d", i), func(p *corev1.Pod) { p.Spec.Containers[0].Env = []corev1.EnvVar{{Name: "TEXT", Value: text}} })
	}
	w.within(30*time.Second, "the Pods", func() bool {
		return w.hostPod("busy-0") != nil && w.hostPod("busy-7") != nil
	})
	w.pod("quiet", nil)
	w.run("quiet")
	ctx, stop := context.WithCancel(t.Context())
	var group sync.WaitGroup
	for i := range busy {
		group.Go(func() {
			for n := 0; ctx.Err() == nil; n++ {
				p := w.virtualPod(fmt.Sprintf("busy-%d", i))
				if p == nil {
					continue
				}
				updated := p.DeepCopy()
				updated.Labels["turn"] = strconv.Itoa(n)
				_ = w.virtual.Patch(ctx, updated, client.MergeFrom(p))
				time.Sleep(20 * time.Millisecond)
			}
		})
	}
	w.eventually("the limit is reached", func() bool { return w.hasEvent(reasonDelayed, "written later") })
	asked := time.Now()
	quiet := w.virtualPod("quiet")
	labelled := quiet.DeepCopy()
	labelled.Labels["tier"] = "front"
	w.must(w.virtual.Patch(t.Context(), labelled, client.MergeFrom(quiet)))
	w.eventually("the change of another Pod", func() bool { return w.hostPod("quiet").Labels[translate.LabelKey("tier")] == "front" })
	t.Logf("a quiet Pod waited %s beside %d busy ones", time.Since(asked).Round(time.Millisecond), busy)
	w.closeAll()
	asked = time.Now()
	w.eventually("all Pods are closed", func() bool { return w.isolated("quiet") && w.isolated("busy-0") && w.isolated("busy-7") })
	t.Logf("all were closed after %s", time.Since(asked).Round(time.Millisecond))
	time.Sleep(time.Until(began.Add(20 * time.Second)))
	bytes, elapsed := written.Load(), time.Since(began).Seconds()
	stop()
	group.Wait()
	// Closing each Pod once does not wait.
	most := burst + elapsed*perSecond + busy*(translate.MaxPodSize+16<<10)
	t.Logf("%d KiB in %.0f s, at most %.0f", bytes>>10, elapsed, most/1024)
	if float64(bytes) > most {
		t.Error("more than the limit")
	}
	if float64(bytes) < burst {
		t.Error("the test did not reach the limit")
	}
	w.within(40*time.Second, "the last labels", func() bool {
		for i := range busy {
			name := fmt.Sprintf("busy-%d", i)
			if w.hostPod(name).Labels[translate.LabelKey("turn")] != w.virtualPod(name).Labels["turn"] {
				return false
			}
		}
		return true
	})
}

// TestShorterTimesToStopWait: the first deletion of a Pod goes at once. Each shorter time after it is a change like others.
func TestShorterTimesToStopWait(t *testing.T) {
	w := newWorld(t)
	const perSecond, burst, pods = 256 << 10, 1 << 20, 4
	w.limit = newBudget(perSecond, burst)
	written := w.countWrites()
	w.start()
	began := time.Now()
	text := base64.StdEncoding.EncodeToString(random(60 << 10))
	name := func(i int) string { return fmt.Sprintf("stops-%d", i) }
	for i := range pods {
		w.pod(name(i), func(p *corev1.Pod) { p.Spec.Containers[0].Env = []corev1.EnvVar{{Name: "TEXT", Value: text}} })
		w.run(name(i))
	}
	last := make([]int64, pods)
	var group sync.WaitGroup
	for i := range pods {
		group.Go(func() {
			for grace := int64(translate.MaxGracePeriod); time.Since(began) < 12*time.Second; grace-- {
				if w.virtual.Delete(t.Context(), w.virtualPod(name(i)), client.GracePeriodSeconds(grace)) == nil {
					last[i] = grace
				}
				time.Sleep(20 * time.Millisecond)
			}
		})
	}
	w.eventually("the first deletions", func() bool {
		for i := range pods {
			if p := w.hostPod(name(i)); p == nil || p.DeletionTimestamp.IsZero() {
				return false
			}
		}
		return true
	})
	group.Wait()
	bytes, elapsed := written.Load(), time.Since(began).Seconds()
	most := burst + elapsed*perSecond + pods*(translate.MaxPodSize+16<<10)
	t.Logf("%d KiB in %.0f s, at most %.0f", bytes>>10, elapsed, most/1024)
	if float64(bytes) > most {
		t.Error("more than the limit")
	}
	if !w.hasEvent(reasonDelayed, "written later") {
		t.Error("nothing had to wait")
	}
	w.eventually("the last time", func() bool {
		for i := range pods {
			if p := w.hostPod(name(i)); p == nil || p.DeletionGracePeriodSeconds == nil || *p.DeletionGracePeriodSeconds != last[i] {
				return false
			}
		}
		return true
	})
	for i := range pods {
		w.kubeletStop(name(i))
	}
}

// TestAStartIsNoNewBurst: a syncer that starts has a part of what may be written at once.
func TestAStartIsNoNewBurst(t *testing.T) {
	b, now := NewBudget(), time.Now()
	if wait := b.wait("a", startBurst-2*writeUnit, now); wait > 0 {
		t.Errorf("the first writes wait %s", wait)
	}
	if wait := b.wait("b", 1<<20, now); wait < 7*time.Second {
		t.Errorf("more than the start waits only %s", wait)
	}
}

// TestAddressesGoAtOnceAboveTheLimit: the address of a Pod that has ended does not wait for the turn of its slice.
func TestAddressesGoAtOnceAboveTheLimit(t *testing.T) {
	w := newWorld(t)
	w.limit = newBudget(512<<10, 1<<20)
	w.serve()
	w.copied()
	const long = 8 * time.Second
	w.indebted(long)
	written, start := w.countWrites(), time.Now()
	w.finish("db")
	w.eventually("the slice is gone", func() bool { return !w.onHost("ext-1", &discoveryv1.EndpointSlice{}) })
	if waited := time.Since(start); waited > long-2*time.Second {
		t.Errorf("the address stayed for %s", waited)
	}
	w.eventually("the slice is back without the address", func() bool {
		return w.onHost("ext-1", &discoveryv1.EndpointSlice{}) && len(w.addresses("ext-1")) == 0
	})
	if waited := time.Since(start); waited < long/2 {
		t.Errorf("the slice did not wait for its turn: %s, %d bytes", waited, written.Load())
	}
}

// TestOrdinaryChangesDoNotMeetTheLimit: an installation with many objects, and a rollout of 50 Pods.
func TestOrdinaryChangesDoNotMeetTheLimit(t *testing.T) {
	w := newWorld(t)
	written := w.countWrites()
	w.serve()
	const pods, objects = 50, 60
	for i := range objects {
		name := fmt.Sprintf("o-%d", i)
		w.secret(name, random(5<<10))
		w.must(w.virtual.Create(t.Context(), w.service(name, nil)))
		w.policy(name, networkingv1.NetworkPolicySpec{PodSelector: metav1.LabelSelector{MatchLabels: map[string]string{"part": name}}, Ingress: []networkingv1.NetworkPolicyIngressRule{{}}})
		if i < 9 {
			w.claim(name, nil)
		}
	}
	rollout := func(version string) {
		for i := range pods {
			w.pod(fmt.Sprintf("%s-%d", version, i), func(p *corev1.Pod) {
				withToken(p)
				c := &p.Spec.Containers[0]
				for n := range 40 {
					c.Env = append(c.Env, corev1.EnvVar{Name: fmt.Sprintf("SETTING_%d", n), Value: strings.Repeat("v", 60)})
				}
				c.EnvFrom = []corev1.EnvFromSource{{SecretRef: &corev1.SecretEnvSource{LocalObjectReference: corev1.LocalObjectReference{Name: fmt.Sprintf("o-%d", i)}}}}
			})
		}
		w.within(60*time.Second, "the Pods of "+version, func() bool {
			for i := range pods {
				if w.hostPod(fmt.Sprintf("%s-%d", version, i)) == nil {
					return false
				}
			}
			return true
		})
	}
	rollout("v1")
	installed := written.Load()
	rollout("v2")
	t.Logf("installation %d KiB, rollout of %d Pods %d KiB, of %d KiB at once", installed>>10, pods, (written.Load()-installed)>>10, writeBurst>>10)
	if n := written.Load(); n > writeBurst/4 {
		t.Errorf("ordinary changes write %d KiB", n>>10)
	}
	if w.hasEvent(reasonDelayed, "") {
		t.Error("ordinary changes met the limit")
	}
}

// TestSizeOfAPod: a Pod that is too large is refused with advice, one that runs cannot grow into one, and one of an
// earlier version goes on.
func TestSizeOfAPod(t *testing.T) {
	w := newWorld(t)
	w.start()
	text := func(size int) []corev1.EnvVar {
		return []corev1.EnvVar{{Name: "TEXT", Value: strings.Repeat("x", size)}}
	}
	w.pod("large", func(p *corev1.Pod) { p.Spec.Containers[0].Env = text(translate.MaxPodSize) })
	w.eventually("the refusal", func() bool {
		c := condition(w.virtualPod("large"), corev1.PodScheduled)
		return c.Reason == reasonRejected && strings.Contains(c.Message, "spec.containers[0].env") && strings.Contains(c.Message, "ConfigMap")
	})
	refused, _, err := w.sweeper.Pods.Guard.refusedFields(t.Context())
	w.must(err)
	if !slices.Contains(strings.Split(refused, "\n"), "Pod 1 spec.containers[*].env") {
		t.Errorf("refused fields %q", refused)
	}
	if w.hostPod("large") != nil {
		t.Error("the Pod is on the host")
	}

	w.pod("web", nil)
	w.run("web")
	many := map[string]string{}
	for i := range 4000 {
		many[fmt.Sprintf("label-%d", i)] = strings.Repeat("x", 60)
	}
	grow := func(name string) {
		p := w.virtualPod(name)
		before := p.DeepCopy()
		for key, value := range many {
			p.Labels[key] = value
		}
		w.must(w.virtual.Patch(t.Context(), p, client.MergeFrom(before)))
	}
	grow("web")
	w.eventually("the labels are too many", func() bool { return w.hasEvent(reasonOpen, "not in effect") })
	w.closeAll()
	w.eventually("the Pod is closed all the same", func() bool { return w.isolated("web") })
	if n := sizeOf(w.hostPod("web")); n > translate.MaxPodSize {
		t.Errorf("the Pod has %d KiB on the host", n>>10)
	}
	p := w.virtualPod("web")
	debug := debugContainer("debug")
	debug.Env = text(translate.MaxPodSize + 20<<10)
	p.Spec.EphemeralContainers = []corev1.EphemeralContainer{debug}
	w.must(w.virtual.SubResource("ephemeralcontainers").Update(t.Context(), p))
	w.eventually("the debug container is refused", func() bool { return w.hasEvent(reasonDebug, "larger than") })

	// What version 0.1.0 has created.
	w.stop()
	w.pod("earlier", func(p *corev1.Pod) { p.Spec.Containers[0].Env = text(300 << 10) })
	options := w.options()
	options.ServiceLinks = translate.ServiceLinksName(w.namespace)
	pod, problems := translate.TranslatePod(w.virtualPod("earlier"), options)
	if len(problems) > 0 {
		t.Fatal(problems)
	}
	w.must(w.host.Create(t.Context(), pod.Host))
	w.start()
	w.run("earlier")
	before := w.virtualPod("earlier")
	changed := before.DeepCopy()
	changed.Labels["tier"], changed.Spec.Containers[0].Image = "front", "example.com/web:2"
	w.must(w.virtual.Patch(t.Context(), changed, client.MergeFrom(before)))
	w.eventually("a larger Pod of an earlier version follows", func() bool {
		h := w.hostPod("earlier")
		return h.Labels[translate.LabelKey("tier")] == "front" && h.Spec.Containers[0].Image == "example.com/web:2"
	})
}

// TestSizeWithManagedFields compares the calculated size of a Pod with the one that the host stores.
func TestSizeWithManagedFields(t *testing.T) {
	w := newWorld(t)
	w.start()
	shapes := map[string]func(*corev1.Pod){
		"text": func(p *corev1.Pod) {
			p.Spec.Containers[0].Env = []corev1.EnvVar{{Name: "TEXT", Value: strings.Repeat("x", 120<<10)}}
		},
		"variables": func(p *corev1.Pod) {
			for i := range 1700 {
				p.Spec.Containers[0].Env = append(p.Spec.Containers[0].Env, corev1.EnvVar{Name: fmt.Sprintf("V%d", i)})
			}
		},
		"labels": func(p *corev1.Pod) {
			for i := range 1300 {
				p.Labels[fmt.Sprintf("example.com/l%d", i)] = ""
			}
		},
		"mounts": func(p *corev1.Pod) {
			p.Spec.Volumes = []corev1.Volume{{Name: "v", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}}}
			for i := range 15 {
				p.Spec.Containers[0].VolumeMounts = append(p.Spec.Containers[0].VolumeMounts, corev1.VolumeMount{Name: "v", MountPath: fmt.Sprintf("/%d/%s", i, strings.Repeat(`"`, 700))})
			}
		},
		"ports": func(p *corev1.Pod) {
			for i := range 900 {
				p.Spec.Containers[0].Ports = append(p.Spec.Containers[0].Ports, corev1.ContainerPort{ContainerPort: int32(i + 1)})
			}
		},
		"arguments": func(p *corev1.Pod) {
			for range 10000 {
				p.Spec.Containers[0].Args = append(p.Spec.Containers[0].Args, "")
			}
		},
		"containers": func(p *corev1.Pod) {
			for i := range 40 {
				p.Spec.Containers = append(p.Spec.Containers, corev1.Container{Name: fmt.Sprintf("c%d", i), Image: "a"})
			}
		},
		"tokens": func(p *corev1.Pod) {
			withToken(p)
			v := p.Spec.Volumes[0].Projected
			for i := range 25 {
				v.Sources = append(v.Sources, corev1.VolumeProjection{ServiceAccountToken: &corev1.ServiceAccountTokenProjection{Path: fmt.Sprint(i), Audience: fmt.Sprint(i), ExpirationSeconds: new(int64(600))}})
			}
		},
	}
	for name, change := range shapes {
		w.pod(name, change)
	}
	for name := range shapes {
		w.eventually(name+" is on the host", func() bool { return w.hostPod(name) != nil })
		stored := sizeOf(w.hostPod(name))
		secret := &corev1.Secret{}
		if w.host.Get(t.Context(), client.ObjectKey{Namespace: w.workload(), Name: translate.TokenSecretName(w.hostPod(name).Name)}, secret) == nil {
			stored += sizeOf(secret)
		}
		t.Logf("%s: %d KiB", name, stored>>10)
		if stored > translate.MaxPodSize*5/4 {
			t.Errorf("%s: a Pod that was not refused takes %d KiB", name, stored>>10)
		}
	}
}

// TestSweeperSparesCopiesOfAWaitingPod: a Pod can wait longer than an unused copy may stay.
func TestSweeperSparesCopiesOfAWaitingPod(t *testing.T) {
	w := newWorld(t)
	w.refuse(func(verb string, obj client.Object, host bool) error {
		if p, ok := obj.(*corev1.Pod); ok && host && verb == "create" && strings.Contains(p.Annotations[translate.AnnotationName], "web") {
			return apierrors.NewServiceUnavailable("later")
		}
		return nil
	})
	w.start()
	w.secret("used", []byte("x"))
	w.pod("web", func(p *corev1.Pod) {
		withToken(p)
		p.Spec.Containers[0].EnvFrom = []corev1.EnvFromSource{{SecretRef: &corev1.SecretEnvSource{LocalObjectReference: corev1.LocalObjectReference{Name: "used"}}}}
	})
	w.eventually("the Pod reaches the host", func() bool { return len(w.hostWrites("create *v1.Secret")) >= 2 })
	copies := func() int {
		list := &corev1.SecretList{}
		w.must(w.host.List(t.Context(), list, client.InNamespace(w.workload()), client.MatchingLabels{names.LabelClusterUID: w.UID}))
		return len(list.Items)
	}
	w.eventually("the copy and the tokens", func() bool { return copies() == 2 })
	w.must(w.sweeper.Sweep(t.Context(), time.Now().Add(sweepAge+time.Minute)))
	if n := copies(); n != 2 {
		t.Errorf("%d of 2 Secrets are left", n)
	}
	w.must(w.virtual.Delete(t.Context(), w.virtualPod("web")))
	w.eventually("the Pod is gone", func() bool { return w.virtualPod("web") == nil })
	w.eventually("the sweeper removes them after the Pod", func() bool {
		w.must(w.sweeper.Sweep(t.Context(), time.Now().Add(sweepAge+time.Minute)))
		return copies() == 0
	})
}
