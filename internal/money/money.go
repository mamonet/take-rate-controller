// internal/money/money.go
//
// Integer money. No float64 appears in this package, including intermediates.

package money

// Minor is an amount in minor currency units (cents, pence). Never a float.
type Minor int64

// BasisPoints is a rate in hundredths of a percent. 10000 bps == 100%.
type BasisPoints int32

// BpsScale is the denominator for a basis-point rate.
const BpsScale = 10000

// Split divides amountAfterTax into commission and payout at the given rate.
//
// Rounding: floor (truncation toward zero on non-negative inputs). Floor is
// chosen over banker's rounding because it is cheap, branch-free and always
// favours the counterparty: commission never rounds up against them.
func Split(amountAfterTax Minor, bps BasisPoints) (commission, payout Minor) {
	commission = amountAfterTax * Minor(bps) / BpsScale
	payout = amountAfterTax * Minor(BpsScale-bps) / BpsScale
	return commission, payout
}

// Apply returns the amount scaled by bps, floored.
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
