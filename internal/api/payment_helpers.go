package api

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
)

// --- Helpers ---

func sha256Hex(data []byte) string {
	h := sha256.Sum256(data)
	return hex.EncodeToString(h[:])
}

func base64Url(data []byte) string {
	return base64.RawURLEncoding.EncodeToString(data)
}
