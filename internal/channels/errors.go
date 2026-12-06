package channels

import (
	"errors"
	"fmt"
)

const (
	CodeMalformed           = "malformed"
	CodeDoublePayment       = "double-payment"
	CodeExists              = "exists"
	CodeTermsViolation      = "terms-violation"
	CodeUnknownChannel      = "unknown-channel"
	CodeNotCredited         = "not-credited"
	CodeClosed              = "closed"
	CodeStale               = "stale"
	CodeExceedsDeposit      = "exceeds-deposit"
	CodeInsufficientPayment = "insufficient-payment"
	CodeBadSignature        = "bad-signature"
	CodeNothingToClose      = "nothing-to-close"
	CodeReissueRefused      = "reissue-refused"
	CodeTooMany             = "too-many-channels"
	CodeTooLarge            = "beef-too-large"
	CodeUnavailable         = "temporarily-unavailable"
)

type Error struct {
	Code string
	err  error
}

func (e *Error) Error() string {
	if e.err == nil {
		return e.Code
	}
	return fmt.Sprintf("%s: %v", e.Code, e.err)
}

func (e *Error) Unwrap() error { return e.err }

func coded(code string, err error) error { return &Error{Code: code, err: err} }

// StaleError carries the node's recorded sequence and amount with a stale
// refusal, so the payer can see which update was recorded (draft §6.4 rule 4).
type StaleError struct {
	Seq    uint64
	Amount uint64
}

func (e *StaleError) Error() string {
	return fmt.Sprintf("sequence and amount must both increase (node has seq %d, amount %d)", e.Seq, e.Amount)
}

func stale(record *Record) error {
	return coded(CodeStale, &StaleError{Seq: record.LastSequence, Amount: record.LastAmount})
}

func ErrorCode(err error) string {
	var e *Error
	if errors.As(err, &e) {
		return e.Code
	}
	return ""
}
