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
	// writeRate and writeBurst limit the bytes per second that the syncer of one cluster writes to the database of the host.
	// It keeps every version of an object until the API server compacts, between five and ten minutes later: here
	// 32 MiB + 600 s * 128 KiB/s = 107 MiB, a twentieth of the default size of etcd. The burst is for the start of a cluster
	// with everything in it, and is there again after four minutes.
	writeRate  = 128 << 10
	writeBurst = 32 << 20
	// startBurst is there when a syncer starts. The rest comes in with the time, so a restart is no new burst.
	startBurst = 8 << 20
	// writeUnit is the least that a write counts, because it also costs an entry in the index and the log of the database.
	writeUnit = 4 << 10
	// turnLife is how long a turn that nobody takes is remembered.
	turnLife = 10 * time.Minute
	// maxTurns is more than the objects that a cluster can have on the host. An object beyond it asks again later.
	maxTurns = 10000
)

// Budget gives out turns to write. An object has one turn at a time and gets the next one behind all that wait then, so one
// that changes all the time does not hold up the others.
type Budget struct {
	mu      sync.Mutex
	limiter *rate.Limiter
	turns   map[string]turn
	pruned  time.Time
	last    time.Time
}

// turn is when an object may be written, and the bytes that are paid for.
type turn struct {
	due  time.Time
	size int
}

// NewBudget returns the budget of one syncer. Everything in the process that writes to the host shares it.
func NewBudget() *Budget {
	b := newBudget(writeRate, writeBurst)
	b.reserve(writeBurst-startBurst, time.Now())
	return b
}

func newBudget(perSecond, burst int) *Budget {
	return &Budget{limiter: rate.NewLimiter(rate.Limit(perSecond), burst), turns: map[string]turn{}}
}

// reserve pays and returns how long the payment is away. The time never goes back: the limiter would give out what has come
// in since then once more.
func (b *Budget) reserve(size int, now time.Time) time.Duration {
	if now.After(b.last) {
		b.last = now
	}
	return b.limiter.ReserveN(b.last, size).DelayFrom(b.last)
}

// wait returns zero when the object may be written now, once, or how long its turn is away. The turn is good for later
// versions of the object; what is larger than the first one pays the rest.
func (b *Budget) wait(key string, size int, now time.Time) time.Duration {
	size = b.price(size)
	b.mu.Lock()
	defer b.mu.Unlock()
	b.prune(now)
	t, known := b.turns[key]
	if now.Before(t.due) {
		return t.due.Sub(now)
	}
	if !known && len(b.turns) >= maxTurns {
		return time.Minute
	}
	if size > t.size {
		if wait := b.reserve(size-t.size, now); wait > 0 {
			b.turns[key] = turn{now.Add(wait), size}
			return wait
		}
	}
	// Only one of those that write the object takes the turn.
	delete(b.turns, key)
	return 0
}

// left returns how long the turn of an object is away, without asking for one.
func (b *Budget) left(key string, now time.Time) time.Duration {
	b.mu.Lock()
	defer b.mu.Unlock()
	return max(0, b.turns[key].due.Sub(now))
}

// failed gives the turn of an object back after a write that did not succeed, so that it pays once.
func (b *Budget) failed(key string, size int, now time.Time) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if _, known := b.turns[key]; !known {
		b.turns[key] = turn{now, b.price(size)}
	}
}

// charge takes the price of a write that does not wait. Those that wait then do it for longer. A turn that is given out
// already stays when it is.
func (b *Budget) charge(size int, now time.Time) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.reserve(min(size, b.limiter.Burst()), now)
}

func (b *Budget) price(size int) int { return min((size/writeUnit+1)*writeUnit, b.limiter.Burst()) }

func (b *Budget) prune(now time.Time) {
	if now.Sub(b.pruned) < turnLife && (len(b.turns) < maxTurns || now.Sub(b.pruned) < time.Minute) {
		return
	}
	b.pruned = now
	for key, t := range b.turns {
		if now.Sub(t.due) > turnLife {
			delete(b.turns, key)
		}
	}
}

// delayedError says that a write waits for its turn.
type delayedError struct {
	kind string
	wait time.Duration
}

func (e *delayedError) Error() string { return fmt.Sprintf("a %s is written in %s", e.kind, e.wait) }
