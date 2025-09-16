// internal/simulate/simulate.go
//
// Generates a synthetic transaction stream, drives it through the real decision
// path, feeds completions back into the aggregate, and collects the series that
// say whether the loop actually converged.
//
// FIX (v2 defect): concurrency was added by handing every worker the same
// *rand.Rand. Two problems, and the quieter one is worse.
//
// The loud problem is the race: rand.Rand is not safe for concurrent use, its
// internal state is mutated without synchronisation, and -race flags it.
//
// The quiet problem is that the run stopped being reproducible. Even with the
// seed fixed, which worker pulled which value depended on goroutine scheduling,
// so the same seed produced a different transaction stream every time. A
// simulation you cannot reproduce cannot be used to justify a parameter choice:
// if a gain change looks better on the next run there is no way to tell whether
// the controller improved or the traffic did. Tuning against an irreproducible
// benchmark is guessing with extra steps.
//
// Fix: each worker gets its own source, seeded deterministically from the run
// seed and the worker index. Worker k always draws the same sequence for a given
// seed regardless of scheduling, and workers never share state. Each worker also
// owns a contiguous slice of the transaction index space, so the set of
// transactions generated is fixed by the seed and the worker count alone.
//
// Note what remains scheduling-dependent by design: the interleaving of
// completions into the shared aggregate, and therefore the exact controller
// trajectory. That is the concurrency being modelled, not noise in the inputs.
// Run with Workers=1 for a bit-identical trajectory.
//
// The RNG shapes traffic only; it never touches a decision.

package simulate

import (
	"math/rand"
	"sort"
	"sync"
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

	// Workers is the number of concurrent decision goroutines. 1 gives a fully
	// deterministic trajectory; higher exercises contention.
	Workers int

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
	Workers:      1,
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
	Workers      int
	Transactions int
	Segments     map[string]*SegmentResult

	// Latencies holds every decision duration, sorted after the run so
	// percentiles are exact rather than estimated from a sketch. Fine at
	// simulation scale; a production path would use a histogram.
	Latencies []time.Duration
}

// ProtectedShareBps is the share of decisions that took zero commission, in
// basis points of the total. Integer, no float.
func (r *Result) ProtectedShareBps() int64 {
	return shareBps(r.count(protectedOf), int64(r.Transactions))
}

// FallbackShareBps is the share of decisions that came from the fallback path.
func (r *Result) FallbackShareBps() int64 {
	return shareBps(r.count(fallbackOf), int64(r.Transactions))
}

// ClampedShareBps is the share of decisions bound by a segment limit.
func (r *Result) ClampedShareBps() int64 {
	return shareBps(r.count(clampedOf), int64(r.Transactions))
}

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
	if p.Workers <= 0 {
		p.Workers = DefaultParams.Workers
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

// workerSeed derives a worker's seed from the run seed and its index. Fixed
// odd multiplier so the streams are well separated and, more importantly,
// reproducible: worker k draws the same values on every run of a given seed.
func workerSeed(runSeed int64, worker int) int64 {
	return runSeed*0x9E3779B1 + int64(worker)*0x7F4A7C15 + 1
}

// Run generates and decides the whole stream, feeding each decision back as a
// completion, and returns the collected series.
func (r *Runner) Run() *Result {
	cfg := r.cfg.Load()

	res := &Result{
		Seed:         r.params.Seed,
		Workers:      r.params.Workers,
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

	var (
		mu   sync.Mutex // guards res during the run
		wg   sync.WaitGroup
		done int
	)

	// Contiguous index ranges, so which transactions exist depends only on the
	// seed and the worker count, never on scheduling.
	per := (r.params.Transactions + r.params.Workers - 1) / r.params.Workers

	for wkr := 0; wkr < r.params.Workers; wkr++ {
		lo := wkr * per
		hi := lo + per
		if hi > r.params.Transactions {
			hi = r.params.Transactions
		}
		if lo >= hi {
			break
		}

		wg.Add(1)
		go func(worker, lo, hi int) {
			defer wg.Done()

			// Each worker owns its source. Never shared, never concurrent.
			rng := rand.New(rand.NewSource(workerSeed(r.params.Seed, worker)))

			for i := lo; i < hi; i++ {
				txn := r.generate(rng, i)

				start := time.Now()
				d, _ := r.engine.Decide(decision.Request{
					ID:             txn.ID,
					Segment:        txn.Segment,
					AmountAfterTax: txn.AmountAfterTax,
					Scores:         txn.Scores,
				})
				lat := time.Since(start)

				// Close the loop: the controller only learns from settled volume.
				r.agg.Complete(d.Segment, d.Commission, d.AmountAfterTax)

				mu.Lock()
				res.Latencies = append(res.Latencies, lat)
				if sr := res.Segments[d.Segment]; sr != nil {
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
				}
				done++
				if done%every == 0 {
					r.sampleLocked(res, done)
				}
				mu.Unlock()
			}
		}(wkr, lo, hi)
	}

	wg.Wait()

	r.sampleLocked(res, r.params.Transactions)
	for name, sr := range res.Segments {
		sr.EffectiveBps = r.agg.EffectiveBps(name)
	}
	sort.Slice(res.Latencies, func(a, b int) bool { return res.Latencies[a] < res.Latencies[b] })

	return res
}

// sampleLocked records one convergence point per segment. Caller holds mu, or
// the run has finished.
func (r *Runner) sampleLocked(res *Result, n int) {
	for name, sr := range res.Segments {
		sr.Series = append(sr.Series, Sample{
			N:            n,
			EffectiveBps: r.agg.EffectiveBps(name),
			TargetBps:    sr.TargetBps,
		})
	}
}

// generate builds one transaction from the worker's own source. Amounts are
// integer minor units throughout; the RNG produces integers directly rather
// than scaling a float.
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
