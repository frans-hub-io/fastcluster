// Copyright The FastCluster Authors.
// SPDX-License-Identifier: Apache-2.0

package syncer

import (
	"sync"
	"time"
)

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
