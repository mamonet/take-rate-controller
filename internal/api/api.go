// internal/api/api.go
//
// HTTP surface: POST /decide, POST /complete, GET /healthz.
//
// Wire format is integer minor units and basis points throughout. No amount
// crosses this boundary as a float: JSON numbers decode straight into
// money.Minor (int64) and money.BasisPoints (int32), so a client sending
// 1234.5 gets a 400 rather than a silently truncated amount.
//
// Malformed input is rejected with 400 because we do not know what was asked.
// A well-formed request always yields a decision: decision.Engine.Decide is
// written to return a usable Decision on every path, with its error reserved
// for the audit log rather than the client.

package api

import (
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"time"

	"github.com/mamonet/take-rate-controller/internal/auditlog"
	"github.com/mamonet/take-rate-controller/internal/decision"
	"github.com/mamonet/take-rate-controller/internal/money"
	"github.com/mamonet/take-rate-controller/internal/signals"
)

// maxBody bounds a request body. Decision requests are small; larger is a
// mistake or an attack.
const maxBody = 64 << 10

// Completer is the narrow aggregate seam the API needs. Keeps the handler off
// the concrete Aggregator.
type Completer interface {
	Complete(segment string, commission, amountAfterTax money.Minor)
}

// Server holds the API dependencies.
type Server struct {
	engine *decision.Engine
	agg    Completer
	audit  *auditlog.Logger
	log    *slog.Logger
}

// New wires a Server.
func New(e *decision.Engine, agg Completer, audit *auditlog.Logger, log *slog.Logger) *Server {
	return &Server{engine: e, agg: agg, audit: audit, log: log}
}

// Routes returns the mux for this API.
func (s *Server) Routes() *http.ServeMux {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /decide", s.handleDecide)
	mux.HandleFunc("POST /complete", s.handleComplete)
	mux.HandleFunc("GET /healthz", s.handleHealthz)
	return mux
}

// decideRequest is the wire form of a decision request. Amounts are integer
// minor units. Tax is supplied separately; commission is taken on the amount
// after tax.
type decideRequest struct {
	ID      string      `json:"id"`
	Segment string      `json:"segment"`
	Amount  money.Minor `json:"amount_minor"`
	Tax     money.Minor `json:"tax_minor"`

	Demand      int32 `json:"demand"`
	Supply      int32 `json:"supply"`
	Opportunity int32 `json:"opportunity"`
}

// decideResponse is the wire form of a decision.
//
// Bps is the authoritative rate. RatePercentDisplay is a preformatted string
// for humans and dashboards only. It is deliberately a string, not a number,
// so nothing downstream can parse it into a float and compute money with it.
type decideResponse struct {
	ID             string            `json:"id"`
	Segment        string            `json:"segment"`
	AmountAfterTax money.Minor       `json:"amount_after_tax_minor"`
	Bps            money.BasisPoints `json:"bps"`
	Commission     money.Minor       `json:"commission_minor"`
	Payout         money.Minor       `json:"payout_minor"`

	RatePercentDisplay string `json:"rate_percent_display"`

	Reason decision.Reason `json:"reason"`
}

func (s *Server) handleDecide(w http.ResponseWriter, r *http.Request) {
	var in decideRequest
	if err := decodeJSON(r, &in); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := in.validate(); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}

	start := time.Now()
	d, derr := s.engine.Decide(in.toRequest())
	if derr != nil {
		// Not returned to the caller. Decide already produced a safe fallback
		// decision; the error only explains which path was taken.
		s.log.Warn("decision fell back", "segment", in.Segment, "id", in.ID, "err", derr)
	}

	s.record(in, d, start)
	writeJSON(w, http.StatusOK, toResponse(d))
}

func (in decideRequest) validate() error {
	switch {
	case in.Segment == "":
		return errors.New("segment is required")
	case in.Amount < 0 || in.Tax < 0:
		return errors.New("amounts must be non-negative")
	case in.Tax > in.Amount:
		return errors.New("tax exceeds amount")
	}
	return nil
}

func (in decideRequest) toRequest() decision.Request {
	return decision.Request{
		ID:             in.ID,
		Segment:        in.Segment,
		AmountAfterTax: in.Amount - in.Tax,
		Scores: signals.Scores{
			Demand:      in.Demand,
			Supply:      in.Supply,
			Opportunity: in.Opportunity,
		},
	}
}

// completeRequest reports a settled transaction so the aggregate learns the
// realised take rate.
type completeRequest struct {
	ID             string      `json:"id"`
	Segment        string      `json:"segment"`
	Commission     money.Minor `json:"commission_minor"`
	AmountAfterTax money.Minor `json:"amount_after_tax_minor"`
}

func (s *Server) handleComplete(w http.ResponseWriter, r *http.Request) {
	var in completeRequest
	if err := decodeJSON(r, &in); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	switch {
	case in.Segment == "":
		writeError(w, http.StatusBadRequest, "segment is required")
		return
	case in.Commission < 0 || in.AmountAfterTax < 0:
		writeError(w, http.StatusBadRequest, "amounts must be non-negative")
		return
	case in.Commission > in.AmountAfterTax:
		writeError(w, http.StatusBadRequest, "commission exceeds amount after tax")
		return
	}

	s.agg.Complete(in.Segment, in.Commission, in.AmountAfterTax)
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleHealthz(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

func toResponse(d decision.Decision) decideResponse {
	return decideResponse{
		ID:                 d.ID,
		Segment:            d.Segment,
		AmountAfterTax:     d.AmountAfterTax,
		Bps:                d.Bps,
		Commission:         d.Commission,
		Payout:             d.Payout,
		RatePercentDisplay: formatPercent(d.Bps),
		Reason:             d.Reason,
	}
}

// record appends the decision to the audit log. Never blocks the response on a
// logging failure.
func (s *Server) record(in decideRequest, d decision.Decision, start time.Time) {
	if s.audit == nil {
		return
	}
	s.audit.Append(auditlog.Record{
		Time:           start,
		RequestID:      d.ID,
		Segment:        d.Segment,
		Amount:         in.Amount,
		Tax:            in.Tax,
		AmountAfterTax: d.AmountAfterTax,
		Controller: auditlog.ControllerState{
			TargetBps: d.Reason.BaseBps,
			ErrorBps:  d.Reason.ControllerBps,
		},
		Signals:      contributions(d.Reason),
		BaseBps:      d.Reason.BaseBps,
		ModulatedBps: d.Reason.PreClampBps(),
		FinalBps:     d.Bps,
		Commission:   d.Commission,
		Payout:       d.Payout,
		Clamped:      d.Reason.Clamped,
		Protected:    d.Reason.Protected,
		Fallback:     d.Reason.Fallback,
		Reason:       d.Reason.Note,
		Latency:      time.Since(start),
	})
}

func contributions(r decision.Reason) []auditlog.SignalContribution {
	out := make([]auditlog.SignalContribution, 0, len(r.Signals))
	for _, c := range r.Signals {
		out = append(out, auditlog.SignalContribution{Name: c.Name, Score: c.Score, Delta: c.Bps})
	}
	return out
}

// decodeJSON reads a bounded, strict JSON body. DisallowUnknownFields turns a
// misspelled amount field into a 400 instead of a silently defaulted zero,
// which on a money API is the difference between a rejected request and a
// wrong payout.
func decodeJSON(r *http.Request, dst any) error {
	dec := json.NewDecoder(http.MaxBytesReader(nil, r.Body, maxBody))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return err
	}
	// Reject trailing content so two concatenated bodies cannot be half-applied.
	if err := dec.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return errors.New("unexpected trailing content in body")
	}
	return nil
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, code int, msg string) {
	writeJSON(w, code, map[string]string{"error": msg})
}

// formatPercent renders bps as a display percentage using integer arithmetic:
// 2035 bps -> "20.35%". Display only, never used for calculation.
func formatPercent(bps money.BasisPoints) string {
	neg := bps < 0
	if neg {
		bps = -bps
	}
	s := itoa(int(bps)/100) + "." + pad2(int(bps)%100) + "%"
	if neg {
		return "-" + s
	}
	return s
}

func pad2(v int) string {
	if v < 10 {
		return "0" + itoa(v)
	}
	return itoa(v)
}

func itoa(v int) string {
	if v == 0 {
		return "0"
	}
	var b [20]byte
	i := len(b)
	for v > 0 {
		i--
		b[i] = byte('0' + v%10)
		v /= 10
	}
	return string(b[i:])
}
