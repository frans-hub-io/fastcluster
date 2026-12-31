// Copyright The FastCluster Authors.
// SPDX-License-Identifier: Apache-2.0

package syncer

import (
	"fmt"
	"sync"
	"time"

	"golang.org/x/time/rate"
)

const (
	// copyRate and copyBurst limit the bytes per second that the copies of one cluster write to the database of the host. It
	// keeps every version of an object until the API server compacts, between five and ten minutes later: here at most
	// 32 MiB + 600 s * 128 KiB/s = 107 MiB, a twentieth of the default size of etcd. The burst is for the start of a cluster
	// with all its Secrets, and is there again after four minutes.
	copyRate  = 128 << 10
	copyBurst = 32 << 20
	// copyUnit is the least that a write counts, because it also costs an entry in the index and the log of the database.
	copyUnit = 4 << 10
	// turnLife is how long a turn that nobody takes is remembered.
	turnLife = 10 * time.Minute
)

// copyBudget gives out turns to write. An object has one turn at a time and gets the next one behind all that wait then, so
// one that changes all the time does not hold up the others.
type copyBudget struct {
	mu      sync.Mutex
	limiter *rate.Limiter
	turns   map[string]turn
	pruned  time.Time
}

// turn is when an object may be written, and the bytes that are paid for.
type turn struct {
	due  time.Time
	size int
}

func newCopyBudget(perSecond, burst int) *copyBudget {
	return &copyBudget{limiter: rate.NewLimiter(rate.Limit(perSecond), burst), turns: map[string]turn{}}
}

// wait returns zero when the object may be written now, once, or how long its turn is away. The turn is good for later
// versions of the object; what is larger than the first one pays the rest.
func (b *copyBudget) wait(key string, size int, now time.Time) time.Duration {
	size = b.price(size)
	b.mu.Lock()
	defer b.mu.Unlock()
	b.prune(now)
	t := b.turns[key]
	if now.Before(t.due) {
		return t.due.Sub(now)
	}
	if size > t.size {
		if wait := b.limiter.ReserveN(now, size-t.size).DelayFrom(now); wait > 0 {
			b.turns[key] = turn{now.Add(wait), size}
			return wait
		}
	}
	// Only one of the Pods that use the object takes the turn.
	delete(b.turns, key)
	return 0
}

// left returns how long the turn of an object is away, without asking for one.
func (b *copyBudget) left(key string, now time.Time) time.Duration {
	b.mu.Lock()
	defer b.mu.Unlock()
	return max(0, b.turns[key].due.Sub(now))
}

// failed gives the turn of an object back after a write that did not succeed, so that it pays once.
func (b *copyBudget) failed(key string, size int, now time.Time) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if _, known := b.turns[key]; !known {
		b.turns[key] = turn{now, b.price(size)}
	}
}

func (b *copyBudget) price(size int) int { return min((size/copyUnit+1)*copyUnit, b.limiter.Burst()) }

func (b *copyBudget) prune(now time.Time) {
	if now.Sub(b.pruned) < turnLife {
		return
	}
	b.pruned = now
	for key, t := range b.turns {
		if now.Sub(t.due) > turnLife {
			delete(b.turns, key)
		}
	}
}

// delayedError says that a copy waits for its turn.
type delayedError struct {
	kind string
	wait time.Duration
}

func (e *delayedError) Error() string { return fmt.Sprintf("a %s is copied in %s", e.kind, e.wait) }
