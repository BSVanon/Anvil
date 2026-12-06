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

func ErrorCode(err error) string {
	var e *Error
	if errors.As(err, &e) {
		return e.Code
	}
	return ""
}
