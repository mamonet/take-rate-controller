// internal/aggregate/aggregate.go
//
// Running effective take rate per segment, fed from completed transactions.

package aggregate

import (
	"sync"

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

// Aggregator tracks per-segment totals.
type Aggregator struct {
	mu  sync.Mutex
	seg map[string]Totals
}

// New returns an empty Aggregator.
func New() *Aggregator {
	return &Aggregator{seg: make(map[string]Totals)}
}

// Complete records a settled transaction.
func (a *Aggregator) Complete(segment string, commission, amountAfterTax money.Minor) {
	a.mu.Lock()
	defer a.mu.Unlock()
	t := a.seg[segment]
	t.Commission += commission
	t.Amount += amountAfterTax
	t.Count++
	a.seg[segment] = t
}

// Totals returns the current totals for a segment.
func (a *Aggregator) Totals(segment string) Totals {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.seg[segment]
}
