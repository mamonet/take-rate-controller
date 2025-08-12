// internal/simulate/simulate.go
//
// Generates a synthetic transaction stream and drives it through the real
// decision path, feeding completions back into the aggregate so the controller
// closes the loop against its own output.
//
// The RNG lives here and only here. It shapes the traffic; it never touches a
// decision. Same seed, same stream.

package simulate

import (
	"math/rand"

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
}

// DefaultParams is a stationary stream across a spread of amounts.
var DefaultParams = Params{
	Seed:         1,
	Transactions: 50000,
	MinAmount:    200,
	MaxAmount:    50000,
	TaxBps:       2000,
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
	if len(p.Segments) == 0 {
		for name := range cfg.Load().Segments {
			p.Segments = append(p.Segments, name)
		}
		sortStrings(p.Segments) // map order is random; the stream must not be
	}
	return &Runner{engine: e, agg: agg, cfg: cfg, params: p}
}

// Run generates and decides the whole stream, feeding each decision back as a
// completion. Returns the number of transactions processed.
func (r *Runner) Run() int {
	rng := rand.New(rand.NewSource(r.params.Seed))

	n := 0
	for i := 0; i < r.params.Transactions; i++ {
		txn := r.generate(rng, i)

		d, _ := r.engine.Decide(decision.Request{
			ID:             txn.ID,
			Segment:        txn.Segment,
			AmountAfterTax: txn.AmountAfterTax,
			Scores:         txn.Scores,
		})

		// Close the loop: the controller only learns from settled volume.
		r.agg.Complete(d.Segment, d.Commission, d.AmountAfterTax)
		n++
	}
	return n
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

func sortStrings(s []string) {
	for i := 1; i < len(s); i++ {
		for j := i; j > 0 && s[j] < s[j-1]; j-- {
			s[j], s[j-1] = s[j-1], s[j]
		}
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
