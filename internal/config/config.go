// internal/config/config.go
//
// Adds hot reload. A reload must never tear a concurrent read: a decision that
// picked up the new MinBps but the old MaxBps could clamp into an interval that
// was never configured. So the whole Config is replaced as one immutable value
// behind an atomic.Pointer, never mutated field by field. A reader loads the
// pointer once and holds a consistent snapshot for the life of its decision.

package config

import (
	"fmt"
	"sync/atomic"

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

// Config is an immutable policy set keyed by segment name. Treat a *Config
// obtained from a Store as read-only; reloads publish a new one.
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

// Store holds the live Config and swaps it atomically on reload.
type Store struct {
	cur atomic.Pointer[Config]
}

// NewStore validates cfg and returns a Store holding it.
func NewStore(cfg *Config) (*Store, error) {
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	s := &Store{}
	s.cur.Store(cfg)
	return s, nil
}

// Load returns the current Config. Lock-free and safe from any goroutine.
// Hold the returned pointer for the whole decision so the policy cannot change
// underneath it mid-way.
func (s *Store) Load() *Config {
	return s.cur.Load()
}

// Reload validates and publishes a replacement Config. On error the previous
// Config stays live, so a bad reload degrades to stale rather than broken.
func (s *Store) Reload(cfg *Config) error {
	if err := cfg.Validate(); err != nil {
		return fmt.Errorf("config: reload rejected: %w", err)
	}
	s.cur.Store(cfg)
	return nil
}
