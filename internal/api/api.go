// internal/api/api.go
//
// HTTP surface: POST /decide, POST /complete, GET /healthz, GET /config,
// GET /aggregate.
//
// FIX (v2 defect): /decide had no deadline of its own. The decision path is
// arithmetic and normally returns in microseconds, but it is not unconditionally
// fast: Adjust takes a per-segment mutex, Complete holds the writer lock while
// it copies the snapshot, and a burst of completions on a hot segment can park
// a decision behind them. Under that stall the handler had no upper bound. It
// would run past the caller's own deadline, the caller would give up, and the
// work would be thrown away - the caller got nothing, and we could not even say
// which rate we would have quoted.
//
// Fix: /decide runs under a bounded context. If the deadline expires the
// handler stops waiting and returns the segment's fallback rate, clamped, with
// 200 and the fallback flag set, then logs that it fired.
//
// Availability of a valid decision beats optimality of one. A fallback rate is
// inside the segment's configured bounds and balances exactly; it is simply not
// the rate the controller would have chosen. That is a small, bounded revenue
// difference on a small fraction of requests. Returning nothing, or an error the
// caller has to invent a rate for, is unbounded: it either blocks the
// transaction or pushes the pricing decision into a caller with no policy, no
// audit trail, and no clamp.
//
// Fallback rate is watched, not ignored. A rising fallback share means the
// decision path is stalling and is an operational alarm, but it degrades the
// price, never the availability.
//
// Wire format is integer minor units and basis points throughout. No amount
// crosses this boundary as a float.

package api

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"time"

	"github.com/mamonet/take-rate-controller/internal/aggregate"
	"github.com/mamonet/take-rate-controller/internal/auditlog"
	"github.com/mamonet/take-rate-controller/internal/config"
	"github.com/mamonet/take-rate-controller/internal/decision"
	"github.com/mamonet/take-rate-controller/internal/money"
	"github.com/mamonet/take-rate-controller/internal/signals"
)

const maxBody = 64 << 10

// DefaultDecideTimeout bounds a single decision. Generous relative to the
// arithmetic, tight relative to any realistic caller deadline: the point is to
// catch a stall, not to police normal work.
const DefaultDecideTimeout = 25 * time.Millisecond

// Completer is the narrow aggregate seam the decision path needs.
type Completer interface {
	Complete(segment string, commission, amountAfterTax money.Minor)
}

// Reporter exposes aggregate state for operational reads.
type Reporter interface {
	Snapshot() map[string]aggregate.Totals
}

// Server holds the API dependencies.
type Server struct {
	engine        *decision.Engine
	cfg           *config.Store
	agg           Completer
	report        Reporter
	audit         *auditlog.Logger
	log           *slog.Logger
	decideTimeout time.Duration
}

// New wires a Server. report may be nil, in which case /aggregate reports empty.
func New(e *decision.Engine, cfg *config.Store, agg Completer, report Reporter, audit *auditlog.Logger, log *slog.Logger) *Server {
	return &Server{
		engine:        e,
		cfg:           cfg,
		agg:           agg,
		report:        report,
		audit:         audit,
		log:           log,
		decideTimeout: DefaultDecideTimeout,
	}
}

// SetDecideTimeout overrides the per-decision deadline. Zero or negative
// disables the bound, which is only sensible in a simulation.
func (s *Server) SetDecideTimeout(d time.Duration) { s.decideTimeout = d }

// Routes returns the mux for this API.
func (s *Server) Routes() *http.ServeMux {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /decide", s.handleDecide)
	mux.HandleFunc("POST /complete", s.handleComplete)
	mux.HandleFunc("GET /healthz", s.handleHealthz)
	mux.HandleFunc("GET /config", s.handleConfig)
	mux.HandleFunc("GET /aggregate", s.handleAggregate)
	return mux
}

type decideRequest struct {
	ID      string      `json:"id"`
	Segment string      `json:"segment"`
	Amount  money.Minor `json:"amount_minor"`
	Tax     money.Minor `json:"tax_minor"`

	Demand      int32 `json:"demand"`
	Supply      int32 `json:"supply"`
	Opportunity int32 `json:"opportunity"`
}

// decideResponse carries the authoritative rate in Bps. RatePercentDisplay is
// a preformatted string for humans only, deliberately not a number so nothing
// downstream can parse it into a float and compute money with it.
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
		// The only case with no decision: we do not know what was asked.
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := in.validate(); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}

	start := time.Now()
	d, timedOut := s.decideBounded(r.Context(), in)

	if timedOut {
		s.log.Warn("decide timed out, fallback returned",
			"segment", in.Segment,
			"id", in.ID,
			"timeout", s.decideTimeout,
			"final_bps", d.Bps,
		)
	}

	s.record(in, d, start)
	writeJSON(w, http.StatusOK, toResponse(d))
}

// decideBounded runs the decision under a deadline and returns the fallback if
// it expires. It always returns a usable Decision.
//
// The engine call runs on its own goroutine so a stalled decision cannot pin
// the handler. That goroutine is not cancelled: it is blocked on a mutex, not
// on I/O, so it will finish shortly and exit on its own. The buffered channel
// means it never blocks on a send nobody is waiting for.
func (s *Server) decideBounded(parent context.Context, in decideRequest) (decision.Decision, bool) {
	req := in.toRequest()

	if s.decideTimeout <= 0 {
		d, err := s.engine.Decide(req)
		s.logEngineErr(in, err)
		return d, false
	}

	ctx, cancel := context.WithTimeout(parent, s.decideTimeout)
	defer cancel()

	type result struct {
		d   decision.Decision
		err error
	}
	ch := make(chan result, 1)
	go func() {
		d, err := s.engine.Decide(req)
		ch <- result{d, err}
	}()

	select {
	case res := <-ch:
		s.logEngineErr(in, res.err)
		return res.d, false
	case <-ctx.Done():
		return s.timeoutFallback(req), true
	}
}

// timeoutFallback builds the deterministic fallback decision for a request
// whose normal path did not finish in time.
func (s *Server) timeoutFallback(req decision.Request) decision.Decision {
	seg, ok := s.cfg.Load().Segment(req.Segment)
	if !ok {
		// Validated segments are checked before we get here, but if the config
		// was reloaded mid-flight and the segment is gone, charge nothing.
		// Zero commission with full payout always balances.
		return decision.Decision{
			ID:             req.ID,
			Segment:        req.Segment,
			AmountAfterTax: req.AmountAfterTax,
			Payout:         req.AmountAfterTax,
			Reason: decision.Reason{
				Fallback:  true,
				Protected: true,
				Note:      string(decision.ReasonUnknownSegment),
			},
		}
	}
	return decision.Fallback(req, seg, decision.ReasonTimeout)
}

func (s *Server) logEngineErr(in decideRequest, err error) {
	if err != nil {
		// Not returned to the caller: Decide already produced a safe decision.
		s.log.Warn("decision fell back", "segment", in.Segment, "id", in.ID, "err", err)
	}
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

// segmentView is one segment's live policy, with a display percentage beside
// each authoritative bps value.
type segmentView struct {
	Name          string            `json:"name"`
	ZeroThreshold money.Minor       `json:"zero_threshold_minor"`
	MinBps        money.BasisPoints `json:"min_bps"`
	MaxBps        money.BasisPoints `json:"max_bps"`
	TargetBps     money.BasisPoints `json:"target_bps"`
	FallbackBps   money.BasisPoints `json:"fallback_bps"`

	Display struct {
		Min      string `json:"min"`
		Max      string `json:"max"`
		Target   string `json:"target"`
		Fallback string `json:"fallback"`
	} `json:"display_percent"`
}

// handleConfig returns the live config snapshot. Reads through the atomic
// pointer, so it shows exactly what the next decision will use.
func (s *Server) handleConfig(w http.ResponseWriter, r *http.Request) {
	cfg := s.cfg.Load()
	out := make(map[string]segmentView, len(cfg.Segments))
	for name, seg := range cfg.Segments {
		v := segmentView{
			Name:          seg.Name,
			ZeroThreshold: seg.ZeroThreshold,
			MinBps:        seg.MinBps,
			MaxBps:        seg.MaxBps,
			TargetBps:     seg.TargetBps,
			FallbackBps:   seg.FallbackBps,
		}
		v.Display.Min = formatPercent(seg.MinBps)
		v.Display.Max = formatPercent(seg.MaxBps)
		v.Display.Target = formatPercent(seg.TargetBps)
		v.Display.Fallback = formatPercent(seg.FallbackBps)
		out[name] = v
	}
	writeJSON(w, http.StatusOK, map[string]any{"segments": out})
}

// aggregateView is one segment's realised volume and effective rate.
type aggregateView struct {
	Commission   money.Minor       `json:"commission_minor"`
	Amount       money.Minor       `json:"amount_after_tax_minor"`
	Count        int64             `json:"count"`
	EffectiveBps money.BasisPoints `json:"effective_bps"`
	TargetBps    money.BasisPoints `json:"target_bps"`
	GapBps       money.BasisPoints `json:"gap_bps"`

	Display struct {
		Effective string `json:"effective"`
		Target    string `json:"target"`
	} `json:"display_percent"`
}

// handleAggregate returns what the controller is steering against, alongside
// each segment's target and the current gap. The gap is the number to look at
// when someone asks whether the loop is converging.
func (s *Server) handleAggregate(w http.ResponseWriter, r *http.Request) {
	out := map[string]aggregateView{}
	if s.report != nil {
		cfg := s.cfg.Load()
		for name, t := range s.report.Snapshot() {
			eff := t.EffectiveBps()
			v := aggregateView{
				Commission:   t.Commission,
				Amount:       t.Amount,
				Count:        t.Count,
				EffectiveBps: eff,
			}
			if seg, ok := cfg.Segment(name); ok {
				v.TargetBps = seg.TargetBps
				v.GapBps = seg.TargetBps - eff
			}
			v.Display.Effective = formatPercent(eff)
			v.Display.Target = formatPercent(v.TargetBps)
			out[name] = v
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"segments": out})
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
