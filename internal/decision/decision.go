// internal/decision/decision.go
//
// Orchestrates one decision: validate -> controller -> modulate -> clamp ->
// money split.
//
// v2 adds the zero-commission threshold. Below a segment's ZeroThreshold the
// transaction is too small for a commission to be worth taking, so the rate is
// zero and the decision is marked protected. This short-circuits before the
// controller, and protected transactions are deliberately not fed back into
// the controller's saturation state: they are policy, not a control outcome.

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

// Decision is the returned rate and split.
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

// Decide returns the rate and split for a request.
func (e *Engine) Decide(req Request) (Decision, error) {
	if req.AmountAfterTax < 0 {
		return Decision{}, fmt.Errorf("decision: negative amount")
	}
	seg, ok := e.cfg.Load().Segment(req.Segment)
	if !ok {
		return Decision{}, fmt.Errorf("decision: unknown segment %q", req.Segment)
	}

	// Protected: too small to charge on. Zero rate, full payout.
	if req.AmountAfterTax <= seg.ZeroThreshold {
		return Decision{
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
		}, nil
	}

	base := seg.TargetBps
	adj := e.ctrl.Adjust(req.Segment, e.agg.EffectiveBps(req.Segment), seg.TargetBps)
	mod := signals.Modulate(req.Scores, e.weights)

	// Clamp last, after every modulation, so nothing can escape the bounds.
	raw := base + adj + mod.Delta
	bps, clamped := money.ClampBps(raw, seg.MinBps, seg.MaxBps)
	e.ctrl.Observe(req.Segment, saturation(raw, bps))

	commission, payout := money.Split(req.AmountAfterTax, bps)

	return Decision{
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
	}, nil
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
