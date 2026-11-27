package txrelay

import (
	"encoding/hex"
	"errors"
	"strings"
)

func normalizeTxID(txid string) (string, error) {
	if len(txid) != 64 || strings.TrimSpace(txid) != txid {
		return "", errors.New("txid must be exactly 64 hexadecimal characters")
	}
	if _, err := hex.DecodeString(txid); err != nil {
		return "", errors.New("txid must be exactly 64 hexadecimal characters")
	}
	return strings.ToLower(txid), nil
}
