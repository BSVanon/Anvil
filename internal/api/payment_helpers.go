package api

import (
	"encoding/base64"
)

// --- Helpers ---

func base64Url(data []byte) string {
	return base64.RawURLEncoding.EncodeToString(data)
}
