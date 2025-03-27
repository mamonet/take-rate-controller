// internal/controller/controller.go
//
// PI control on the gap between the realised effective take rate and the
// segment target. Output is a bps adjustment applied to the base rate.
//
// FIX (v1 defect): integral windup.
//
// In v1 the integrator accumulated error unconditionally. Suppose a segment
// sits at its MaxBps clamp because the target is unreachable given current
// traffic. Every decision still reports a positive error, the integral keeps
// growing, and the controller keeps demanding more rate that the clamp discards.
// The controller cannot see that its output is being thrown away. After a few
// thousand such decisions the integral is enormous. Then conditions change and
// the target becomes reachable - but the accumulated term now dominates, the
// controller drives hard against the opposite bound, and it has to unwind that
// whole history one decision at a time before it comes back. That is a large
// overshoot and a slow recovery, caused entirely by integrating error the
// actuator could not act on.
//
// Two standard anti-windup measures, both applied here:
//
//  1. Conditional integration. The caller reports, via Observe, whether the
//     previous output was saturated (clamped) and in which direction. While
//     saturated we stop integrating error that pushes further into the clamp.
//     Error pushing back off the bound is still integrated, so the controller
//     recovers immediately when conditions turn.
//
//  2. A hard clamp on the integral itself. Bounds the worst case even if the
//     saturation signal is missed or a segment is reconfigured, and keeps the
//     integral's contribution comparable in magnitude to the proportional term.
//
// All arithmetic is integer. Gains are numerator/denominator pairs.

package controller

import (
	"sync"

	"github.com/mamonet/take-rate-controller/internal/money"
)

// Saturation reports how the previous output was clamped.
type Saturation int8

const (
	// NotSaturated means the previous output was used as computed.
	NotSaturated Saturation = 0
	// SaturatedLow means the previous output was clamped up to MinBps.
	SaturatedLow Saturation = -1
	// SaturatedHigh means the previous output was clamped down to MaxBps.
	SaturatedHigh Saturation = 1
)

// Gains are the PI tuning constants as numerator/denominator pairs, keeping
// the control law in integer arithmetic.
type Gains struct {
	// PNum/PDen is the proportional gain.
	PNum, PDen int64
	// INum/IDen is the integral gain.
	INum, IDen int64
	// IntegralLimit bounds |integral| in accumulated bps. Anti-windup.
	IntegralLimit int64
	// OutputLimit bounds |adjustment| in bps, so the controller can trim the
	// base rate but never replace it.
	OutputLimit int64
}

// DefaultGains reacts to a third of the current error with a slow integral
// trim, and caps the integral so its contribution stays within roughly the
// output limit.
var DefaultGains = Gains{
	PNum: 1, PDen: 3,
	INum: 1, IDen: 40,
	IntegralLimit: 20000,
	OutputLimit:   500,
}

type state struct {
	integral int64
	sat      Saturation
}

// Controller holds per-segment PI state.
type Controller struct {
	gains Gains
	mu    sync.Mutex
	seg   map[string]*state
}

// New returns a Controller with the given gains.
func New(g Gains) *Controller {
	if g.PDen == 0 {
		g.PDen = 1
	}
	if g.IDen == 0 {
		g.IDen = 1
	}
	return &Controller{gains: g, seg: make(map[string]*state)}
}

// Adjust returns the bps adjustment for a segment given the realised effective
// rate and the target. Positive means charge more. The result is bounded by
// OutputLimit.
func (c *Controller) Adjust(segment string, effective, target money.BasisPoints) money.BasisPoints {
	err := int64(target) - int64(effective)

	c.mu.Lock()
	defer c.mu.Unlock()
	s := c.stateFor(segment)

	// Conditional integration: skip error that pushes further into a bound we
	// are already pinned against, since the actuator cannot act on it.
	windingUp := (s.sat == SaturatedHigh && err > 0) || (s.sat == SaturatedLow && err < 0)
	if !windingUp {
		s.integral = clamp64(s.integral+err, c.gains.IntegralLimit)
	}

	p := err * c.gains.PNum / c.gains.PDen
	i := s.integral * c.gains.INum / c.gains.IDen
	return money.BasisPoints(clamp64(p+i, c.gains.OutputLimit))
}

// Observe records whether the decision derived from the last Adjust was
// clamped. The decision path must call this after clamping, otherwise the
// anti-windup logic is blind and only the integral limit protects us.
func (c *Controller) Observe(segment string, sat Saturation) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.stateFor(segment).sat = sat
}

// Integral exposes the current integrator value for the audit log.
func (c *Controller) Integral(segment string) int64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.stateFor(segment).integral
}

// Reset clears the integrator and saturation state for a segment. Use after a
// config change that moves the target, so old error is not carried across.
func (c *Controller) Reset(segment string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.seg, segment)
}

func (c *Controller) stateFor(segment string) *state {
	s := c.seg[segment]
	if s == nil {
		s = &state{}
		c.seg[segment] = s
	}
	return s
}

func clamp64(v, limit int64) int64 {
	if limit <= 0 {
		return v
	}
	switch {
	case v > limit:
		return limit
	case v < -limit:
		return -limit
	default:
		return v
	}
}
