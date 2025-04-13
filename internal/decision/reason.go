// internal/decision/reason.go
//
// Why the rate is what it is. Every decision carries one, and the terms add up:
// BaseBps + ControllerBps + SignalBps is the pre-clamp rate, and FinalBps is
// that clamped. If the two differ, Clamped says so. This is what makes a rate
// defensible after the fact rather than merely produced.

package decision

import (
	"github.com/mamonet/take-rate-controller/internal/money"
	"github.com/mamonet/take-rate-controller/internal/signals"
)

// Reason is the structured attribution for one decision.
type Reason struct {
	// BaseBps is the segment's starting rate before any adjustment.
	BaseBps money.BasisPoints `json:"base_bps"`
	// ControllerBps is the PI controller's contribution.
	ControllerBps money.BasisPoints `json:"controller_bps"`
	// Signals is the per-signal breakdown, before the signal total cap.
	Signals []signals.Contribution `json:"signals,omitempty"`
	// SignalBps is the combined, capped signal contribution.
	SignalBps money.BasisPoints `json:"signal_bps"`
	// SignalsCapped reports whether the signal total cap bound the sum.
	SignalsCapped bool `json:"signals_capped"`
	// Clamped reports whether the segment bounds bound the final rate.
	Clamped bool `json:"clamped"`
	// Protected reports a zero-commission transaction below the threshold.
	Protected bool `json:"protected"`
	// Fallback reports that the normal path did not produce this decision.
	Fallback bool `json:"fallback"`
	// FinalBps is the rate actually applied.
	FinalBps money.BasisPoints `json:"final_bps"`
	// Note is free text: the fallback cause or the protection trigger.
	Note string `json:"note,omitempty"`
}

// PreClampBps is the rate the pipeline produced before clamping.
func (r Reason) PreClampBps() money.BasisPoints {
	return r.BaseBps + r.ControllerBps + r.SignalBps
}

// LogAttrs returns flat key/value pairs for structured logging.
func (r Reason) LogAttrs() []any {
	attrs := []any{
		"base_bps", r.BaseBps,
		"controller_bps", r.ControllerBps,
		"signal_bps", r.SignalBps,
		"final_bps", r.FinalBps,
		"clamped", r.Clamped,
		"protected", r.Protected,
		"fallback", r.Fallback,
	}
	for _, c := range r.Signals {
		attrs = append(attrs, "signal_"+c.Name+"_bps", c.Bps)
	}
	if r.Note != "" {
		attrs = append(attrs, "note", r.Note)
	}
	return attrs
}
