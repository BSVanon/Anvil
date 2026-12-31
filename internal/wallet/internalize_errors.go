package wallet

import (
	"database/sql"
	"database/sql/driver"
	"errors"
	"strings"

	"github.com/mattn/go-sqlite3"
)

// The SPV verdict from pkg/storage/internal/actions/internalize_verify.go:61.
const internalizeProofNotVerifiedText = "provided beef is not valid"

// internalizeRefusalTexts are the verdicts InternalizeRefused recognizes.
// go-wallet-toolbox v0.192.3 has no error types for them, so use the stable
// part of each verdict's text.
var internalizeRefusalTexts = []string{
	// pkg/wallet/wallet.go:676, the wallet's own validation of the arguments.
	"invalid internalize action args:",
	internalizeProofNotVerifiedText,
	// internalize_verify.go:39: "failed to create atomic beef from bytes: %w".
	"failed to create atomic beef from bytes",
	// pkg/storage/internal/actions/internalize.go:425: "output index %d is out
	// of range of provided tx outputs count %d".
	"out of range of provided tx outputs count",
}

// InternalizeRefused reports a conclusive wallet refusal of the BEEF,
// its proofs or the selected output.
func InternalizeRefused(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, ErrBasketOutputRefused) {
		return true
	}
	text := err.Error()
	for _, conclusive := range internalizeRefusalTexts {
		if strings.Contains(text, conclusive) {
			return true
		}
	}
	return false
}

// InternalizeProofNotVerified reports the toolbox verdict shared by a missing
// block header and a proof root that disagrees with the stored header.
func InternalizeProofNotVerified(err error) bool {
	return err != nil && strings.Contains(err.Error(), internalizeProofNotVerifiedText)
}

// internalizeStorageFailed recognizes typed errors from the wallet's SQLite store.
func internalizeStorageFailed(err error) bool {
	var sqliteErr sqlite3.Error
	return errors.As(err, &sqliteErr) || errors.Is(err, driver.ErrBadConn) || errors.Is(err, sql.ErrConnDone)
}
