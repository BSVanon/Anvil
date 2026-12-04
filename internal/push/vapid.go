// Package push sends contentless Web Push wake-ups (RFC 8030 with VAPID,
// RFC 8292) to the browsers and apps of a messagebox owner.
//
// A push carries no body: no sender, size, scope or content, so there is no
// RFC 8291 payload encryption. Each push is a POST with an empty body that
// tells the device to fetch from its home node.
//
// The node holds a VAPID key of its own. An owner may instead hand the node a
// P-256 key pair for one subscription, so a subscription made in the browser
// with that public key (the browser binds a subscription to the key it was
// made with) can be woken by any node that holds the same pair.
//
// Nothing here is logged with an endpoint or a key: an endpoint is a
// capability URL, and a private key is a secret.
package push

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"math/big"
	"strings"
	"time"
)

// maxJWTLifetime is the longest a VAPID token may live (RFC 8292 section 2).
const maxJWTLifetime = 12 * time.Hour

// jwtLifetime is how long the node's tokens live. Under the 12 hour limit, with
// room for clock skew at the push service.
const jwtLifetime = time.Hour

// ErrKeyMismatch is returned when a supplied public key does not derive from
// the supplied private key, or either is malformed. It names neither key.
var ErrKeyMismatch = errors.New("push: the VAPID key pair is not a valid P-256 pair")

// GenerateKey makes a new P-256 key.
func GenerateKey() (*ecdsa.PrivateKey, error) {
	return ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
}

func decodeB64(s string) ([]byte, error) {
	return base64.RawURLEncoding.DecodeString(strings.TrimRight(strings.TrimSpace(s), "="))
}

// EncodePrivate is the stored and wire form of a private key: the raw 32-byte
// scalar in unpadded base64url.
func EncodePrivate(key *ecdsa.PrivateKey) (string, error) {
	raw, err := key.Bytes()
	if err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(raw), nil
}

// EncodePublic is the form a browser takes as applicationServerKey: the
// 65-byte uncompressed point in unpadded base64url.
func EncodePublic(key *ecdsa.PublicKey) (string, error) {
	raw, err := key.Bytes()
	if err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(raw), nil
}

// ParsePrivate decodes a raw base64url P-256 private key.
func ParsePrivate(encoded string) (*ecdsa.PrivateKey, error) {
	raw, err := decodeB64(encoded)
	if err != nil || len(raw) != 32 {
		return nil, ErrKeyMismatch
	}
	key, err := ecdsa.ParseRawPrivateKey(elliptic.P256(), raw)
	if err != nil {
		return nil, ErrKeyMismatch
	}
	return key, nil
}

// ParsePair decodes a VAPID pair and checks that the public key derives from
// the private key. It cannot check the pair against a subscription: the
// PushSubscription JSON does not carry its applicationServerKey, so the app
// must subscribe with this public key.
func ParsePair(private, public string) (*ecdsa.PrivateKey, error) {
	key, err := ParsePrivate(private)
	if err != nil {
		return nil, err
	}
	want, err := decodeB64(public)
	if err != nil || len(want) != 65 || want[0] != 4 {
		return nil, ErrKeyMismatch
	}
	got, err := key.PublicKey.Bytes()
	if err != nil || subtle.ConstantTimeCompare(got, want) != 1 {
		return nil, ErrKeyMismatch
	}
	return key, nil
}

type jwtHeader struct {
	Typ string `json:"typ"`
	Alg string `json:"alg"`
}

type jwtClaims struct {
	Aud string `json:"aud"`
	Exp int64  `json:"exp"`
	Sub string `json:"sub,omitempty"`
}

// signJWT returns an ES256 token (RFC 7518 section 3.4: raw r||s) for aud, the
// push service's origin. The lifetime is clamped to the 12 hour ceiling.
func signJWT(key *ecdsa.PrivateKey, aud, sub string, now time.Time, lifetime time.Duration) (string, error) {
	if lifetime <= 0 || lifetime > maxJWTLifetime {
		lifetime = maxJWTLifetime
	}
	header, err := json.Marshal(jwtHeader{Typ: "JWT", Alg: "ES256"})
	if err != nil {
		return "", err
	}
	claims, err := json.Marshal(jwtClaims{Aud: aud, Exp: now.Add(lifetime).Unix(), Sub: sub})
	if err != nil {
		return "", err
	}
	enc := base64.RawURLEncoding
	input := enc.EncodeToString(header) + "." + enc.EncodeToString(claims)
	digest := sha256.Sum256([]byte(input))
	r, s, err := ecdsa.Sign(rand.Reader, key, digest[:])
	if err != nil {
		return "", err
	}
	sig := make([]byte, 64)
	r.FillBytes(sig[:32])
	s.FillBytes(sig[32:])
	return input + "." + enc.EncodeToString(sig), nil
}

// VerifyJWT checks an ES256 token against a public key and returns its aud, sub
// and exp. It exists for tests of a fake push service and for tools; the node
// itself only signs.
func VerifyJWT(token string, pub *ecdsa.PublicKey) (aud, sub string, exp int64, err error) {
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return "", "", 0, errors.New("push: malformed token")
	}
	sig, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil || len(sig) != 64 {
		return "", "", 0, errors.New("push: malformed signature")
	}
	digest := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	r := new(big.Int).SetBytes(sig[:32])
	s := new(big.Int).SetBytes(sig[32:])
	if !ecdsa.Verify(pub, digest[:], r, s) {
		return "", "", 0, errors.New("push: bad signature")
	}
	raw, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return "", "", 0, err
	}
	var claims jwtClaims
	if err := json.Unmarshal(raw, &claims); err != nil {
		return "", "", 0, err
	}
	return claims.Aud, claims.Sub, claims.Exp, nil
}

// CheckSubscriptionKeys checks the keys of a standard PushSubscription: the
// browser's P-256 public key (65 bytes) and its auth secret (16 bytes), each
// in base64url. A contentless push does not use them, so the node does not
// keep them.
func CheckSubscriptionKeys(p256dh, auth string) bool {
	pub, err := decodeB64(p256dh)
	if err != nil || len(pub) != 65 || pub[0] != 4 {
		return false
	}
	secret, err := decodeB64(auth)
	return err == nil && len(secret) == 16
}
