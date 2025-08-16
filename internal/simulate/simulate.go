// internal/simulate/simulate.go
//
// Generates a synthetic transaction stream, drives it through the real decision
// path, feeds completions back into the aggregate, and collects the series that
// say whether the loop actually converged.
//
// v2 adds measurement. A run that only reports a final effective rate cannot
// distinguish a controller that settled from one that is still oscillating and
// happened to be near target on the last sample, so the series is sampled
// throughout, not summarised at the end.
//
// The RNG shapes traffic only; it never touches a decision. Same seed, same
// stream.

package simulate

import (
	"math/rand"
	"sort"
	"time"

	"github.com/mamonet/take-rate-controller/internal/aggregate"
	"github.com/mamonet/take-rate-controller/internal/config"
	"github.com/mamonet/take-rate-controller/internal/decision"
	"github.com/mamonet/take-rate-controller/internal/money"
	"github.com/mamonet/take-rate-controller/internal/signals"
)

// Params configures a run.
type Params struct {
	Seed         int64
	Transactions int
	Segments     []string

	// MinAmount and MaxAmount bound the generated gross amount in minor units.
	MinAmount money.Minor
	MaxAmount money.Minor

	// TaxBps is the tax rate applied to the gross amount.
	TaxBps money.BasisPoints

	// Samples is how many convergence points to record across the run.
	Samples int
}

// DefaultParams is a stationary stream across a spread of amounts.
var DefaultParams = Params{
	Seed:         1,
	Transactions: 50000,
	MinAmount:    200,
	MaxAmount:    50000,
	TaxBps:       2000,
	Samples:      40,
}

// Txn is one generated transaction.
type Txn struct {
	ID             string
	Segment        string
	Amount         money.Minor
	Tax            money.Minor
	AmountAfterTax money.Minor
	Scores         signals.Scores
}

// Sample is one point on the convergence series for one segment.
type Sample struct {
	N            int
	EffectiveBps money.BasisPoints
	TargetBps    money.BasisPoints
}

// GapBps is the signed distance from target. Positive means under-charging.
func (s Sample) GapBps() money.BasisPoints { return s.TargetBps - s.EffectiveBps }

// SegmentResult is the outcome for one segment.
type SegmentResult struct {
	Name         string
	Count        int64
	TargetBps    money.BasisPoints
	EffectiveBps money.BasisPoints
	Series       []Sample

	Protected int64
	Clamped   int64
	Fallback  int64
}

// Result is a whole run.
type Result struct {
	Seed         int64
	Transactions int
	Segments     map[string]*SegmentResult

	// Latencies holds every decision duration, sorted after the run so
	// percentiles are exact rather than estimated from a sketch. Fine at
	// simulation scale; a production path would use a histogram.
	Latencies []time.Duration
}

// ProtectedShareBps is the share of decisions that took zero commission,
// in basis points of the total. Integer, no float.
func (r *Result) ProtectedShareBps() int64 { return shareBps(r.count(protectedOf), int64(r.Transactions)) }

// FallbackShareBps is the share of decisions that came from the fallback path.
func (r *Result) FallbackShareBps() int64 { return shareBps(r.count(fallbackOf), int64(r.Transactions)) }

// ClampedShareBps is the share of decisions bound by a segment limit.
func (r *Result) ClampedShareBps() int64 { return shareBps(r.count(clampedOf), int64(r.Transactions)) }

func protectedOf(s *SegmentResult) int64 { return s.Protected }
func fallbackOf(s *SegmentResult) int64  { return s.Fallback }
func clampedOf(s *SegmentResult) int64   { return s.Clamped }

func (r *Result) count(f func(*SegmentResult) int64) int64 {
	var t int64
	for _, s := range r.Segments {
		t += f(s)
	}
	return t
}

func shareBps(n, total int64) int64 {
	if total == 0 {
		return 0
	}
	return n * money.BpsScale / total
}

// LatencyPercentile returns the pth percentile decision latency. Call after
// Run, which sorts the sample.
func (r *Result) LatencyPercentile(p int) time.Duration {
	if len(r.Latencies) == 0 {
		return 0
	}
	i := len(r.Latencies) * p / 100
	if i >= len(r.Latencies) {
		i = len(r.Latencies) - 1
	}
	return r.Latencies[i]
}

// Runner drives a stream through the decision path.
type Runner struct {
	engine *decision.Engine
	agg    *aggregate.Aggregator
	cfg    *config.Store
	params Params
}

// NewRunner wires a Runner.
func NewRunner(e *decision.Engine, agg *aggregate.Aggregator, cfg *config.Store, p Params) *Runner {
	if p.Transactions <= 0 {
		p.Transactions = DefaultParams.Transactions
	}
	if p.MaxAmount <= 0 {
		p.MinAmount, p.MaxAmount = DefaultParams.MinAmount, DefaultParams.MaxAmount
	}
	if p.Samples <= 0 {
		p.Samples = DefaultParams.Samples
	}
	if len(p.Segments) == 0 {
		for name := range cfg.Load().Segments {
			p.Segments = append(p.Segments, name)
		}
		sort.Strings(p.Segments) // map order is random; the stream must not be
	}
	return &Runner{engine: e, agg: agg, cfg: cfg, params: p}
}

// Run generates and decides the whole stream, feeding each decision back as a
// completion, and returns the collected series.
func (r *Runner) Run() *Result {
	rng := rand.New(rand.NewSource(r.params.Seed))
	cfg := r.cfg.Load()

	res := &Result{
		Seed:         r.params.Seed,
		Transactions: r.params.Transactions,
		Segments:     make(map[string]*SegmentResult, len(r.params.Segments)),
		Latencies:    make([]time.Duration, 0, r.params.Transactions),
	}
	for _, name := range r.params.Segments {
		sr := &SegmentResult{Name: name}
		if seg, ok := cfg.Segment(name); ok {
			sr.TargetBps = seg.TargetBps
		}
		res.Segments[name] = sr
	}

	every := r.params.Transactions / r.params.Samples
	if every < 1 {
		every = 1
	}

	for i := 0; i < r.params.Transactions; i++ {
		txn := r.generate(rng, i)

		start := time.Now()
		d, _ := r.engine.Decide(decision.Request{
			ID:             txn.ID,
			Segment:        txn.Segment,
			AmountAfterTax: txn.AmountAfterTax,
			Scores:         txn.Scores,
		})
		res.Latencies = append(res.Latencies, time.Since(start))

		// Close the loop: the controller only learns from settled volume.
		r.agg.Complete(d.Segment, d.Commission, d.AmountAfterTax)

		sr := res.Segments[d.Segment]
		if sr == nil {
			continue
		}
		sr.Count++
		if d.Reason.Protected {
			sr.Protected++
		}
		if d.Reason.Clamped {
			sr.Clamped++
		}
		if d.Reason.Fallback {
			sr.Fallback++
		}

		if (i+1)%every == 0 {
			r.sample(res, i+1)
		}
	}

	r.sample(res, r.params.Transactions)
	for name, sr := range res.Segments {
		sr.EffectiveBps = r.agg.EffectiveBps(name)
	}
	sort.Slice(res.Latencies, func(a, b int) bool { return res.Latencies[a] < res.Latencies[b] })

	return res
}

// sample records one convergence point per segment from the live aggregate.
func (r *Runner) sample(res *Result, n int) {
	for name, sr := range res.Segments {
		sr.Series = append(sr.Series, Sample{
			N:            n,
			EffectiveBps: r.agg.EffectiveBps(name),
			TargetBps:    sr.TargetBps,
		})
	}
}

// generate builds one transaction. Amounts are integer minor units throughout;
// the RNG produces integers directly rather than scaling a float.
func (r *Runner) generate(rng *rand.Rand, i int) Txn {
	seg := r.params.Segments[rng.Intn(len(r.params.Segments))]

	span := int64(r.params.MaxAmount - r.params.MinAmount)
	amount := r.params.MinAmount
	if span > 0 {
		amount += money.Minor(rng.Int63n(span + 1))
	}

	tax := money.Apply(amount, r.params.TaxBps)

	return Txn{
		ID:             "sim-" + itoa(i),
		Segment:        seg,
		Amount:         amount,
		Tax:            tax,
		AmountAfterTax: amount - tax,
		Scores: signals.Scores{
			Demand:      int32(rng.Intn(signals.ScoreScale + 1)),
			Supply:      int32(rng.Intn(signals.ScoreScale + 1)),
			Opportunity: int32(rng.Intn(signals.ScoreScale + 1)),
		},
	}
}

func itoa(v int) string {
	if v == 0 {
		return "0"
	}
	neg := v < 0
	if neg {
		v = -v
	}
	var b [20]byte
	i := len(b)
	for v > 0 {
		i--
		b[i] = byte('0' + v%10)
		v /= 10
	}
	if neg {
		i--
		b[i] = '-'
	}
	return string(b[i:])
}
