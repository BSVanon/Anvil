package sidecar

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"strconv"
	"strings"
	"time"
)

const DefaultMaxSkew = 60 * time.Second

const (
	HeaderPrefix          = "X-Anvil-Sidecar-"
	HeaderIdentityKey     = HeaderPrefix + "Identity-Key"
	HeaderSatoshisPaid    = HeaderPrefix + "Satoshis-Paid"
	HeaderPaymentAccepted = HeaderPrefix + "Payment-Accepted"
	HeaderPaymentTxid     = HeaderPrefix + "Payment-Txid"
	HeaderRequestID       = HeaderPrefix + "Request-Id"
	HeaderTimestamp       = HeaderPrefix + "Timestamp"
	HeaderSignature       = HeaderPrefix + "Signature"
)

type Caller struct {
	IdentityKey  string
	SatoshisPaid int64
	Accepted     bool
	Txid         string
}

type Fields struct {
	Method   string
	Path     string // Escaped path on the wire, without the query.
	RawQuery string
	Caller
	RequestID  string
	Timestamp  int64
	BodySHA256 [sha256.Size]byte
}

func (f Fields) canonical() string {
	return strings.Join([]string{
		f.Method, f.Path, f.RawQuery, f.IdentityKey,
		strconv.FormatInt(f.SatoshisPaid, 10), strconv.FormatBool(f.Accepted),
		f.Txid, f.RequestID, strconv.FormatInt(f.Timestamp, 10),
		hex.EncodeToString(f.BodySHA256[:]),
	}, "\n")
}

func (f Fields) singleLine() bool {
	return singleLine(f.Method, f.Path, f.RawQuery, f.IdentityKey, f.Txid, f.RequestID)
}

func singleLine(fields ...string) bool {
	for _, field := range fields {
		if strings.ContainsAny(field, "\r\n") {
			return false
		}
	}
	return true
}

// Sign uses the secret's stored lowercase hex text as the HMAC key.
// It returns an empty string if any field contains a line break.
func Sign(secret string, fields Fields) string {
	if !fields.singleLine() {
		return ""
	}
	mac := hmac.New(sha256.New, []byte(secret))
	_, _ = mac.Write([]byte(fields.canonical()))
	return "v1=" + hex.EncodeToString(mac.Sum(nil))
}

func Verify(secret string, fields Fields, header string, now time.Time, maxSkew time.Duration) bool {
	if maxSkew <= 0 {
		maxSkew = DefaultMaxSkew
	}
	// Both ends use whole Unix seconds. Bound the field before time arithmetic.
	if fields.Timestamp < now.Add(-maxSkew).Unix() || fields.Timestamp > now.Add(maxSkew).Unix() {
		return false
	}
	if !strings.HasPrefix(header, "v1=") || len(header) != 3+sha256.Size*2 || secret == "" || !fields.singleLine() {
		return false
	}
	return hmac.Equal([]byte(Sign(secret, fields)), []byte(header))
}
