// internal/decision/fallback.go
//
// The deterministic last resort. No controller state, no signals, no config
// lookup beyond the segment already in hand: the segment's FallbackBps,
// clamped, split, returned. Same inputs always produce the same output.
//
// Fallback never returns an error. A caller that reaches here has already
// failed once; handing it an error to deal with instead of a decision just
// moves the failure somewhere with less context.

package decision

import (
	"github.com/mamonet/take-rate-controller/internal/config"
	"github.com/mamonet/take-rate-controller/internal/money"
)

// FallbackCause says why the fallback fired. Recorded in the audit log.
type FallbackCause string

// Fallback causes.
const (
	ReasonTimeout        FallbackCause = "context deadline exceeded"
	ReasonImbalance      FallbackCause = "invariant violated: commission + payout != amount"
	ReasonNegativePayout FallbackCause = "split produced a negative component"
	ReasonNegativeAmount FallbackCause = "request amount is negative"
	ReasonUnknownSegment FallbackCause = "unknown segment"
	ReasonInternal       FallbackCause = "internal error"
)

// Fallback returns the segment's configured fallback decision.
//
// It is written to be incapable of failing: clamp the configured rate, split by
// subtraction, and if the amount is somehow unusable charge nothing. Zero
// commission with full payout always balances.
func Fallback(req Request, seg config.Segment, cause FallbackCause) Decision {
	amount := req.AmountAfterTax
	if amount < 0 {
		amount = 0
	}

	bps, clamped := money.ClampBps(seg.FallbackBps, seg.MinBps, seg.MaxBps)
	protected := amount <= seg.ZeroThreshold
	if protected {
		bps = 0
	}

	commission, payout := money.Split(amount, bps)

	// Belt and braces: if anything about that split looks wrong, charge zero.
	// Zero is always safe and always balances.
	if commission < 0 || payout < 0 || !money.Balances(amount, commission, payout) {
		bps, commission, payout = 0, 0, amount
	}

	return Decision{
		ID:             req.ID,
		Segment:        req.Segment,
		AmountAfterTax: amount,
		Bps:            bps,
		Commission:     commission,
		Payout:         payout,
		Reason: Reason{
			BaseBps:   seg.FallbackBps,
			FinalBps:  bps,
			Clamped:   clamped,
			Protected: protected,
			Fallback:  true,
			Note:      string(cause),
		},
	}
}
