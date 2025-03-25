// internal/aggregate/aggregate.go
//
// FIX (v1 defect): readers took the same mutex as the writer. Every decision on
// the hot path therefore queued behind completion writes, and decisions queued
// behind each other, turning a read of two counters into the contention point
// of the service.
//
// Fix: writers keep the mutex among themselves and publish an immutable
// snapshot through an atomic.Pointer. Readers load the pointer and never lock.
//
// Why stale-but-consistent beats locked-and-current: the controller integrates
// error over thousands of transactions, so a snapshot a few completions behind
// changes the computed adjustment by a fraction of a basis point and the next
// decision picks the difference up anyway. A torn read - commission from one
// instant, amount from another - would instead yield an effective rate that
// never existed and feed a nonsense error into the integral. Lag is harmless
// here; inconsistency is not, and a lock buys correctness we already have by
// snapshotting.

package aggregate

import (
	"sync"
	"sync/atomic"

	"github.com/mamonet/take-rate-controller/internal/money"
)

// Totals is the accumulated volume for one segment.
type Totals struct {
	Commission money.Minor
	Amount     money.Minor
	Count      int64
}

// EffectiveBps is the realised take rate across the accumulated volume.
func (t Totals) EffectiveBps() money.BasisPoints {
	return money.EffectiveBps(t.Commission, t.Amount)
}

// snapshot is an immutable per-segment view. Never mutated after publication.
type snapshot map[string]Totals

// Aggregator tracks per-segment totals with lock-free reads.
type Aggregator struct {
	mu   sync.Mutex // writers only
	live map[string]Totals
	snap atomic.Pointer[snapshot]
}

// New returns an empty Aggregator.
func New() *Aggregator {
	a := &Aggregator{live: make(map[string]Totals)}
	s := snapshot{}
	a.snap.Store(&s)
	return a
}

// Complete records a settled transaction and republishes the snapshot.
// Copy-on-write: cost is proportional to segment count, which is small and
// bounded by config, not to transaction volume.
func (a *Aggregator) Complete(segment string, commission, amountAfterTax money.Minor) {
	a.mu.Lock()
	defer a.mu.Unlock()

	t := a.live[segment]
	t.Commission += commission
	t.Amount += amountAfterTax
	t.Count++
	a.live[segment] = t

	next := make(snapshot, len(a.live))
	for k, v := range a.live {
		next[k] = v
	}
	a.snap.Store(&next)
}

// Totals returns the last published totals for a segment. Lock-free; may lag
// the newest completions by one write.
func (a *Aggregator) Totals(segment string) Totals {
	return (*a.snap.Load())[segment]
}

// EffectiveBps returns the last published effective rate for a segment.
func (a *Aggregator) EffectiveBps(segment string) money.BasisPoints {
	return a.Totals(segment).EffectiveBps()
}

// Snapshot returns a copy of all published totals, for reporting.
func (a *Aggregator) Snapshot() map[string]Totals {
	s := *a.snap.Load()
	out := make(map[string]Totals, len(s))
	for k, v := range s {
		out[k] = v
	}
	return out
}
