// Copyright The FastCluster Authors.
// SPDX-License-Identifier: Apache-2.0

package syncer

import (
	"crypto/sha256"
	"fmt"
	"hash/fnv"
	"slices"
	"sync"
	"time"

	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// textRecorder makes the text a part of the action. The recorder joins Events that differ only in their text into the
// first one, and the developer would read an old reason.
type textRecorder struct{ events.EventRecorder }

func (r textRecorder) Eventf(regarding, related runtime.Object, kind, reason, action, format string, args ...any) {
	note := fmt.Sprintf(format, args...)
	hash := fnv.New32a()
	_, _ = hash.Write([]byte(note))
	r.EventRecorder.Eventf(regarding, related, kind, reason, fmt.Sprintf("%s-%08x", action, hash.Sum32()), "%s", note)
}

// noticePeriod is shorter than the life of an Event, so that a refusal stays visible as long as it lasts.
const noticePeriod = 25 * time.Minute

type notice struct {
	uid  types.UID
	hash [sha256.Size]byte
	at   time.Time
}

// notices keeps a reconciler from repeating the same Event each time it looks at an object. The keys are names, because
// nothing else is known of an object that is gone.
type notices struct{ sync.Map }

// first reports whether the text is new for this object, or old enough to be repeated.
func (n *notices) first(obj client.Object, text string, now time.Time) bool {
	key, next := client.ObjectKeyFromObject(obj), notice{obj.GetUID(), sha256.Sum256([]byte(text)), now}
	if v, ok := n.Load(key); ok {
		if last := v.(notice); last.uid == next.uid && last.hash == next.hash && now.Sub(last.at) < noticePeriod {
			return false
		}
	}
	n.Store(key, next)
	return true
}

func (n *notices) forget(key types.NamespacedName) { n.Delete(key) }

// refusals remembers the debug containers that the host has refused, by the name of the Pod. One Pod is never reconciled
// twice at the same time.
type refusals struct{ sync.Map }

type refused struct {
	uid        types.UID
	containers []string
}

func (r *refusals) of(pod client.Object) refused {
	if v, ok := r.Load(client.ObjectKeyFromObject(pod)); ok && v.(refused).uid == pod.GetUID() {
		return v.(refused)
	}
	return refused{uid: pod.GetUID()}
}

func (r *refusals) has(pod client.Object, container string) bool {
	return slices.Contains(r.of(pod).containers, container)
}

func (r *refusals) add(pod client.Object, container string) {
	known := r.of(pod)
	known.containers = append(slices.Clone(known.containers), container)
	r.Store(client.ObjectKeyFromObject(pod), known)
}
