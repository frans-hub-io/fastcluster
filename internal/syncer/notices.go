// Copyright The FastCluster Authors.
// SPDX-License-Identifier: Apache-2.0

package syncer

import (
	"fmt"
	"hash/fnv"
	"sync"
	"time"

	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/tools/events"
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
	text string
	at   time.Time
}

// notices keeps a reconciler from repeating the same Event each time it looks at an object.
type notices struct{ sync.Map }

// first reports whether the text is new for this object, or old enough to be repeated.
func (n *notices) first(uid, text string, now time.Time) bool {
	if last, ok := n.Load(uid); ok && last.(notice).text == text && now.Sub(last.(notice).at) < noticePeriod {
		return false
	}
	n.Store(uid, notice{text, now})
	return true
}

func (n *notices) forget(uid string) { n.Delete(uid) }
