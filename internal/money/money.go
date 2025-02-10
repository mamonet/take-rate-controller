// internal/money/money.go
//
// FIX (v1 defect): v1 computed commission and payout with two independent
// integer divisions. Both truncate, so for most amounts the pair summed to one
// minor unit less than the input - a cent silently vanishing on every
// transaction, invisible until someone reconciled the ledger.
//
// Fix: divide once. Compute commission, then derive payout by subtraction.
// commission + payout == amountAfterTax then holds by construction, for every
// input, with no rounding argument required. This is the whole reason this
// package exists as a package rather than two lines inline in the decision path.
//
// Integer money. No float64 appears here, including intermediates.

package money

// Minor is an amount in minor currency units (cents, pence). Never a float.
type Minor int64

// BasisPoints is a rate in hundredths of a percent. 10000 bps == 100%.
type BasisPoints int32

// BpsScale is the denominator for a basis-point rate.
const BpsScale = 10000

// Split divides amountAfterTax into commission and payout at the given rate.
//
// Rounding: commission floors (truncates toward zero for non-negative inputs),
// so the residual unit always lands in the payout. Floor is chosen over
// banker's rounding because it is cheap, deterministic and never rounds up
// against the counterparty.
//
// Payout is derived by subtraction, never divided. That is what makes the sum
// exact rather than approximately right.
func Split(amountAfterTax Minor, bps BasisPoints) (commission, payout Minor) {
	commission = amountAfterTax * Minor(bps) / BpsScale
	payout = amountAfterTax - commission
	return commission, payout
}

// Balances reports whether a split sums back to its input. The decision path
// calls this before returning; it should never be false.
func Balances(amountAfterTax, commission, payout Minor) bool {
	return commission+payout == amountAfterTax
}

// Apply returns amount scaled by bps, floored.
func Apply(amount Minor, bps BasisPoints) Minor {
	return amount * Minor(bps) / BpsScale
}

// EffectiveBps returns commission as a rate of amount, floored. Zero amount
// yields zero rather than a division fault.
func EffectiveBps(commission, amount Minor) BasisPoints {
	if amount == 0 {
		return 0
	}
	return BasisPoints(commission * BpsScale / amount)
}

// ClampBps constrains v to [min, max]. Callers apply this last, after all
// modulation, so no signal can push a rate out of its segment bounds.
func ClampBps(v, min, max BasisPoints) (BasisPoints, bool) {
	switch {
	case v < min:
		return min, true
	case v > max:
		return max, true
	default:
		return v, false
	}
}
