// internal/auditlog/auditlog.go
//
// Append-only structured decision log. Every decision that leaves the decision
// path lands here: inputs, controller state, each signal contribution, the
// final rate, and the clamped/protected/fallback flags.
//
// The destination is an io.Writer seam rather than a hardcoded os.Stdout, so a
// deployment can point this at a file, a pipe, or a shipping agent without the
// decision path knowing. Same reason the record is a struct and not a format
// string: the consumer of an audit log is a query, not a human reading tail -f.

package auditlog

import (
	"io"
	"log/slog"
	"time"

	"github.com/mamonet/take-rate-controller/internal/money"
)

// SignalContribution is one signal's effect on the rate, in basis points.
// Delta is signed: negative protects the counterparty, positive takes more.
type SignalContribution struct {
	Name  string           `json:"name"`
	Score int32            `json:"score"`
	Delta money.BasisPoints `json:"delta_bps"`
}

// ControllerState is the PI controller's state at the moment of the decision.
// Recorded so a rate can be explained after the fact without replaying the
// whole stream.
type ControllerState struct {
	EffectiveBps money.BasisPoints `json:"effective_bps"`
	TargetBps    money.BasisPoints `json:"target_bps"`
	ErrorBps     money.BasisPoints `json:"error_bps"`
	Proportional money.BasisPoints `json:"proportional_bps"`
	Integral     money.BasisPoints `json:"integral_bps"`
	Windup       bool              `json:"integral_clamped"`
}

// Record is one decision. Amounts are integer minor units; rates are basis
// points. No float appears in this struct.
type Record struct {
	Time     time.Time `json:"time"`
	RequestID string   `json:"request_id"`
	Segment  string    `json:"segment"`

	// Inputs.
	Amount         money.Minor `json:"amount_minor"`
	Tax            money.Minor `json:"tax_minor"`
	AmountAfterTax money.Minor `json:"amount_after_tax_minor"`

	// Controller and signals.
	Controller ControllerState      `json:"controller"`
	Signals    []SignalContribution `json:"signals"`

	// Rate as it moved through the path. BaseBps is the controller's output,
	// ModulatedBps is after signals, FinalBps is after the clamp.
	BaseBps      money.BasisPoints `json:"base_bps"`
	ModulatedBps money.BasisPoints `json:"modulated_bps"`
	FinalBps     money.BasisPoints `json:"final_bps"`

	// Money out.
	Commission money.Minor `json:"commission_minor"`
	Payout     money.Minor `json:"payout_minor"`

	// Flags.
	Clamped   bool `json:"clamped"`
	Protected bool `json:"protected"`
	Fallback  bool `json:"fallback"`

	Reason  string `json:"reason"`
	Latency time.Duration `json:"latency_ns"`
}

// Logger appends decision records. Safe for concurrent use: slog handlers
// serialize their own writes.
type Logger struct {
	log *slog.Logger
}

// New builds a Logger writing JSON lines to w. Passing a nil Writer is a
// programming error, not a runtime condition, so it is not guarded here;
// callers pass io.Discard when they want the log off.
func New(w io.Writer) *Logger {
	h := slog.NewJSONHandler(w, &slog.HandlerOptions{Level: slog.LevelInfo})
	return &Logger{log: slog.New(h).With("stream", "decision")}
}

// FromSlog wraps an existing slog.Logger, for callers that already have one
// configured with the process-wide handler.
func FromSlog(l *slog.Logger) *Logger {
	return &Logger{log: l.With("stream", "decision")}
}

// Append writes one decision record. It never returns an error: an audit
// write failing must not fail the decision that was already made and returned.
// A dropped log line is an operational problem, a rejected payment is a
// customer one.
func (l *Logger) Append(r Record) {
	if l == nil || l.log == nil {
		return
	}
	l.log.LogAttrs(nil, slog.LevelInfo, "decision", r.attrs()...)
}

func (r Record) attrs() []slog.Attr {
	sig := make([]any, 0, len(r.Signals)*2)
	for _, s := range r.Signals {
		sig = append(sig, slog.Group(s.Name,
			slog.Int64("score", int64(s.Score)),
			slog.Int64("delta_bps", int64(s.Delta)),
		))
	}

	return []slog.Attr{
		slog.Time("time", r.Time),
		slog.String("request_id", r.RequestID),
		slog.String("segment", r.Segment),

		slog.Int64("amount_minor", int64(r.Amount)),
		slog.Int64("tax_minor", int64(r.Tax)),
		slog.Int64("amount_after_tax_minor", int64(r.AmountAfterTax)),

		slog.Group("controller",
			slog.Int64("effective_bps", int64(r.Controller.EffectiveBps)),
			slog.Int64("target_bps", int64(r.Controller.TargetBps)),
			slog.Int64("error_bps", int64(r.Controller.ErrorBps)),
			slog.Int64("proportional_bps", int64(r.Controller.Proportional)),
			slog.Int64("integral_bps", int64(r.Controller.Integral)),
			slog.Bool("integral_clamped", r.Controller.Windup),
		),
		slog.Group("signals", sig...),

		slog.Int64("base_bps", int64(r.BaseBps)),
		slog.Int64("modulated_bps", int64(r.ModulatedBps)),
		slog.Int64("final_bps", int64(r.FinalBps)),

		slog.Int64("commission_minor", int64(r.Commission)),
		slog.Int64("payout_minor", int64(r.Payout)),

		slog.Bool("clamped", r.Clamped),
		slog.Bool("protected", r.Protected),
		slog.Bool("fallback", r.Fallback),

		slog.String("reason", r.Reason),
		slog.Int64("latency_ns", r.Latency.Nanoseconds()),
	}
}
