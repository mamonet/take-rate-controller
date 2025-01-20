// internal/money/errors.go

package money

import "errors"

var (
	// ErrNegativePayout means a split would leave the counterparty owing money.
	ErrNegativePayout = errors.New("money: payout is negative")

	// ErrInvariantViolated means commission + payout did not equal the input.
	ErrInvariantViolated = errors.New("money: commission + payout != amount after tax")

	// ErrOutOfBounds means a rate or amount fell outside its permitted range.
	ErrOutOfBounds = errors.New("money: value out of bounds")
)
