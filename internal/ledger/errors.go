package ledger

import "errors"

var (
	ErrAccountNotFound         = errors.New("ledger: account not found")
	ErrIdempotencyConflict     = errors.New("ledger: idempotency key reused with different request")
	ErrInsufficientFunds       = errors.New("ledger: insufficient funds")
	ErrAccountCurrencyMismatch = errors.New("ledger: account currency does not match transfer amount")
	ErrSelfTransfer            = errors.New("ledger: from and to accounts are the same")
	ErrInvalidAmount           = errors.New("ledger: amount must be positive")
	ErrInvalidInput            = errors.New("ledger: invalid input")
	ErrNilUUIDOwner            = errors.New("ledger: caller owner_id is the nil UUID")
	ErrForbidden               = errors.New("ledger: caller is not permitted to perform this operation")
	ErrSystemAccountNotFound   = errors.New("ledger: required system account is not seeded for currency")
)
