//go:build !linux

package main

import (
	"errors"
	"io"
)

// readIdentityTerminalPassphrase reads with echo off only on Linux, the one
// platform Anvil deploys to; elsewhere the passphrase comes from stdin.
func readIdentityTerminalPassphrase(io.Writer, bool) ([]byte, error) {
	return nil, errors.New("reading a passphrase from the terminal needs Linux; use --passphrase-stdin")
}
