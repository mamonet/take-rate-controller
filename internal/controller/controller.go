// internal/controller/controller.go
//
// PI control on the gap between the realised effective take rate and the
// segment target. Output is a bps adjustment applied to the base rate.

package controller

import (
	"sync"

	"github.com/mamonet/take-rate-controller/internal/money"
)

// Gains are the PI tuning constants, expressed as numerator/denominator pairs
// so the control law stays in integer arithmetic.
type Gains struct {
	// PNum/PDen is the proportional gain.
	PNum, PDen int64
	// INum/IDen is the integral gain.
	INum, IDen int64
}

// DefaultGains is a conservative starting point: react to a third of the
// current error, plus a slow integral trim.
var DefaultGains = Gains{PNum: 1, PDen: 3, INum: 1, IDen: 40}

// state is the per-segment integrator.
type state struct {
	integral int64 // accumulated bps error
}

// Controller holds per-segment PI state.
type Controller struct {
	gains Gains
	mu    sync.Mutex
	seg   map[string]*state
}

// New returns a Controller with the given gains.
func New(g Gains) *Controller {
	return &Controller{gains: g, seg: make(map[string]*state)}
}

// Adjust returns the bps adjustment to apply for a segment, given the realised
// effective rate and the target. Positive means charge more.
func (c *Controller) Adjust(segment string, effective, target money.BasisPoints) money.BasisPoints {
	err := int64(target) - int64(effective)

	c.mu.Lock()
	defer c.mu.Unlock()

	s := c.seg[segment]
	if s == nil {
		s = &state{}
		c.seg[segment] = s
	}
	s.integral += err

	p := err * c.gains.PNum / c.gains.PDen
	i := s.integral * c.gains.INum / c.gains.IDen
	return money.BasisPoints(p + i)
}

// Reset clears the integrator for a segment.
func (c *Controller) Reset(segment string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.seg, segment)
}
