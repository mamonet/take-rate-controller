// internal/config/config.go

package config

import (
	"fmt"

	"github.com/mamonet/take-rate-controller/internal/money"
)

// Segment holds the rate policy for one class of transaction.
type Segment struct {
	// Name identifies the segment in requests and audit records.
	Name string `json:"name"`
	// ZeroThreshold is the amount after tax at or below which commission is
	// zero and the transaction is marked protected.
	ZeroThreshold money.Minor `json:"zero_threshold"`
	// MinBps and MaxBps are the hard clamp bounds applied last.
	MinBps money.BasisPoints `json:"min_bps"`
	MaxBps money.BasisPoints `json:"max_bps"`
	// TargetBps is the aggregate effective rate the controller steers toward.
	TargetBps money.BasisPoints `json:"target_bps"`
	// FallbackBps is used when the normal path fails or times out.
	FallbackBps money.BasisPoints `json:"fallback_bps"`
}

// Config is the full in-memory policy set, keyed by segment name.
type Config struct {
	Segments map[string]Segment `json:"segments"`
}

// Segment returns the named segment.
func (c *Config) Segment(name string) (Segment, bool) {
	s, ok := c.Segments[name]
	return s, ok
}

// Validate checks every segment. It reports the first fault found.
func (c *Config) Validate() error {
	if len(c.Segments) == 0 {
		return fmt.Errorf("config: no segments defined")
	}
	for name, s := range c.Segments {
		if err := s.validate(); err != nil {
			return fmt.Errorf("config: segment %q: %w", name, err)
		}
	}
	return nil
}

func (s Segment) validate() error {
	if s.ZeroThreshold < 0 {
		return fmt.Errorf("zero threshold is negative")
	}
	if s.MinBps < 0 || s.MaxBps < 0 || s.TargetBps < 0 || s.FallbackBps < 0 {
		return fmt.Errorf("rates must be non-negative")
	}
	if s.MinBps > s.MaxBps {
		return fmt.Errorf("min %d > max %d", s.MinBps, s.MaxBps)
	}
	if s.TargetBps < s.MinBps || s.TargetBps > s.MaxBps {
		return fmt.Errorf("target %d outside [%d,%d]", s.TargetBps, s.MinBps, s.MaxBps)
	}
	if s.FallbackBps < s.MinBps || s.FallbackBps > s.MaxBps {
		return fmt.Errorf("fallback %d outside [%d,%d]", s.FallbackBps, s.MinBps, s.MaxBps)
	}
	if s.MaxBps > money.BpsScale {
		return fmt.Errorf("max %d exceeds 100%%", s.MaxBps)
	}
	return nil
}
