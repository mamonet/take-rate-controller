// internal/signals/signals.go
//
// Signals nudge the rate; they never set it. Each score maps to a small bps
// delta with its own cap, and the sum is capped again. Contributions are
// returned separately so the audit log can attribute the final number.

package signals

import "github.com/mamonet/take-rate-controller/internal/money"

// ScoreScale is the denominator for a score. Scores run 0..ScoreScale.
const ScoreScale = 1000

// Scores are the normalised inputs, each in [0, ScoreScale].
type Scores struct {
	// Demand is buyer pressure. High demand supports a higher rate.
	Demand int32
	// Supply is inventory availability. High supply softens the rate.
	Supply int32
	// Opportunity is the value of winning this transaction. High opportunity
	// softens the rate to improve the chance of closing.
	Opportunity int32
}

// Weights cap each signal's contribution in bps and the combined total.
type Weights struct {
	DemandBps      int32
	SupplyBps      int32
	OpportunityBps int32
	TotalBps       int32
}

// DefaultWeights keeps any single signal inside 40 bps and the combined
// modulation inside 80 bps, well under a typical base rate.
var DefaultWeights = Weights{DemandBps: 40, SupplyBps: 30, OpportunityBps: 30, TotalBps: 80}

// Contribution is one signal's effect on the rate.
type Contribution struct {
	Name  string            `json:"name"`
	Score int32             `json:"score"`
	Bps   money.BasisPoints `json:"bps"`
}

// Result is the combined modulation and its breakdown.
type Result struct {
	// Delta is the bounded total adjustment in bps.
	Delta money.BasisPoints `json:"delta"`
	// Parts are the per-signal contributions before the total cap.
	Parts []Contribution `json:"parts"`
	// Capped reports whether the total cap bound the sum.
	Capped bool `json:"capped"`
}

// Modulate maps scores to a bounded bps delta.
//
// Each score is centred on the midpoint: ScoreScale/2 is neutral and
// contributes nothing. Demand pushes the rate up, supply and opportunity push
// it down. Deterministic integer arithmetic, no float.
func Modulate(s Scores, w Weights) Result {
	d := lever(clampScore(s.Demand), w.DemandBps)
	sp := -lever(clampScore(s.Supply), w.SupplyBps)
	op := -lever(clampScore(s.Opportunity), w.OpportunityBps)

	parts := []Contribution{
		{Name: "demand", Score: clampScore(s.Demand), Bps: money.BasisPoints(d)},
		{Name: "supply", Score: clampScore(s.Supply), Bps: money.BasisPoints(sp)},
		{Name: "opportunity", Score: clampScore(s.Opportunity), Bps: money.BasisPoints(op)},
	}

	sum := d + sp + op
	capped := false
	if lim := int64(w.TotalBps); lim > 0 {
		switch {
		case sum > lim:
			sum, capped = lim, true
		case sum < -lim:
			sum, capped = -lim, true
		}
	}
	return Result{Delta: money.BasisPoints(sum), Parts: parts, Capped: capped}
}

// lever maps a score to [-maxBps, +maxBps], zero at the midpoint.
func lever(score int32, maxBps int32) int64 {
	return int64(score-ScoreScale/2) * int64(maxBps) / (ScoreScale / 2)
}

func clampScore(v int32) int32 {
	switch {
	case v < 0:
		return 0
	case v > ScoreScale:
		return ScoreScale
	default:
		return v
	}
}
