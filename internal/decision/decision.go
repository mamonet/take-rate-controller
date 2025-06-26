// internal/decision/decision.go
//
// Orchestrates one decision:
// validate -> protect -> controller -> modulate -> clamp -> split -> verify.
//
// FIX (v2 defect): the invariant commission + payout == amountAfterTax was
// assumed, not checked. money.Split is written so it holds by construction, but
// "the code is written so it can't happen" is exactly the assumption that ships
// a rounding bug. A future edit to Split, a change of rounding direction, or an
// overflow on an absurd amount would all produce an unbalanced decision that
// this package would have handed straight to the caller and the ledger.
//
// Fail closed. Verify the split before returning. If it does not balance, do
// not return it, do not attempt a correction on the spot - drop to the
// deterministic fallback and record why. A decision we cannot prove balances is
// worth less than a boring one we can.
//
// Every path returns a Decision. Errors here are for logging, never returned in
// place of a decision by the callers on the request path.

package decision

import (
	"fmt"

	"github.com/mamonet/take-rate-controller/internal/aggregate"
	"github.com/mamonet/take-rate-controller/internal/config"
	"github.com/mamonet/take-rate-controller/internal/controller"
	"github.com/mamonet/take-rate-controller/internal/money"
	"github.com/mamonet/take-rate-controller/internal/signals"
)

// Request is one transaction awaiting a rate.
type Request struct {
	ID             string         `json:"id"`
	Segment        string         `json:"segment"`
	AmountAfterTax money.Minor    `json:"amount_after_tax"`
	Scores         signals.Scores `json:"scores"`
}

// Decision is the returned rate and split. Commission plus Payout always
// equals AmountAfterTax; this is verified before the value leaves the package.
type Decision struct {
	ID             string            `json:"id"`
	Segment        string            `json:"segment"`
	AmountAfterTax money.Minor       `json:"amount_after_tax"`
	Bps            money.BasisPoints `json:"bps"`
	Commission     money.Minor       `json:"commission"`
	Payout         money.Minor       `json:"payout"`
	Reason         Reason            `json:"reason"`
}

// Engine produces decisions from config, aggregate state and the controller.
type Engine struct {
	cfg     *config.Store
	agg     *aggregate.Aggregator
	ctrl    *controller.Controller
	weights signals.Weights
}

// NewEngine wires an Engine.
func NewEngine(cfg *config.Store, agg *aggregate.Aggregator, ctrl *controller.Controller, w signals.Weights) *Engine {
	return &Engine{cfg: cfg, agg: agg, ctrl: ctrl, weights: w}
}

// Decide returns the rate and split for a request. It always returns a usable
// Decision; a non-nil error accompanies a fallback decision and is for the
// audit log, not for the caller to substitute.
func (e *Engine) Decide(req Request) (Decision, error) {
	cfg := e.cfg.Load() // one snapshot for the whole decision
	seg, ok := cfg.Segment(req.Segment)
	if !ok {
		return unknownSegment(req), fmt.Errorf("decision: unknown segment %q", req.Segment)
	}
	if req.AmountAfterTax < 0 {
		return Fallback(req, seg, ReasonNegativeAmount), money.ErrOutOfBounds
	}

	// Protected: too small to charge on. Zero rate, full payout.
	if req.AmountAfterTax <= seg.ZeroThreshold {
		d := Decision{
			ID:             req.ID,
			Segment:        req.Segment,
			AmountAfterTax: req.AmountAfterTax,
			Bps:            0,
			Commission:     0,
			Payout:         req.AmountAfterTax,
			Reason: Reason{
				BaseBps:   seg.TargetBps,
				FinalBps:  0,
				Protected: true,
				Note:      "amount at or below segment zero threshold",
			},
		}
		return verified(d, req, seg)
	}

	base := seg.TargetBps
	adj := e.ctrl.Adjust(req.Segment, e.agg.EffectiveBps(req.Segment), seg.TargetBps)
	mod := signals.Modulate(req.Scores, e.weights)

	// Clamp last, after every modulation, so no signal can escape the bounds.
	raw := base + adj + mod.Delta
	bps, clamped := money.ClampBps(raw, seg.MinBps, seg.MaxBps)
	e.ctrl.Observe(req.Segment, saturation(raw, bps))

	commission, payout := money.Split(req.AmountAfterTax, bps)

	d := Decision{
		ID:             req.ID,
		Segment:        req.Segment,
		AmountAfterTax: req.AmountAfterTax,
		Bps:            bps,
		Commission:     commission,
		Payout:         payout,
		Reason: Reason{
			BaseBps:       base,
			ControllerBps: adj,
			Signals:       mod.Parts,
			SignalBps:     mod.Delta,
			SignalsCapped: mod.Capped,
			Clamped:       clamped,
			FinalBps:      bps,
		},
	}
	return verified(d, req, seg)
}

// verified enforces the money invariants. Anything it rejects becomes a
// fallback rather than a returned imbalance.
func verified(d Decision, req Request, seg config.Segment) (Decision, error) {
	if d.Payout < 0 || d.Commission < 0 {
		return Fallback(req, seg, ReasonNegativePayout), money.ErrNegativePayout
	}
	if !money.Balances(d.AmountAfterTax, d.Commission, d.Payout) {
		return Fallback(req, seg, ReasonImbalance), money.ErrInvariantViolated
	}
	return d, nil
}

// unknownSegment handles a request naming no configured segment. There is no
// segment policy to fall back to, so charge nothing rather than guess.
func unknownSegment(req Request) Decision {
	amount := req.AmountAfterTax
	if amount < 0 {
		amount = 0
	}
	return Decision{
		ID:             req.ID,
		Segment:        req.Segment,
		AmountAfterTax: amount,
		Bps:            0,
		Commission:     0,
		Payout:         amount,
		Reason: Reason{
			Fallback:  true,
			Protected: true,
			Note:      string(ReasonUnknownSegment),
		},
	}
}

func saturation(raw, final money.BasisPoints) controller.Saturation {
	switch {
	case raw > final:
		return controller.SaturatedHigh
	case raw < final:
		return controller.SaturatedLow
	default:
		return controller.NotSaturated
	}
}
