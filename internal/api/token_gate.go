package api

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/BSVanon/Anvil/internal/envelope"
	"github.com/BSVanon/Anvil/internal/netguard"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
)

// TokenGate verifies signed credentials for token-gated topics (Model 4).
// The app sells access credentials independently — the node only verifies
// the credential's signature against the pubkey declared in the envelope's
// monetization metadata. No funds flow through the node.
//
// Credential format (X-App-Token header):
//
//	<signature_hex>:<message_hex>
//
// Where message is: sha256(topic + ":" + timestamp_unix)
// The timestamp must be within the validity window (default 5 minutes).
// The signature is DER-encoded, verified against the auth_pubkey from
// the topic's envelope monetization metadata.
type TokenGate struct {
	resolver       *TopicMonetizationResolver
	enabled        bool
	validityWindow time.Duration
	logger         *slog.Logger
}

// NewTokenGate creates a token gating middleware.
// Returns nil if token gating is disabled or no resolver is available.
func NewTokenGate(resolver *TopicMonetizationResolver, enabled bool, loggers ...*slog.Logger) *TokenGate {
	if !enabled || resolver == nil {
		return nil
	}
	logger := slog.Default()
	if len(loggers) > 0 && loggers[0] != nil {
		logger = loggers[0]
	}
	return &TokenGate{
		resolver:       resolver,
		enabled:        true,
		validityWindow: 5 * time.Minute,
		logger:         logger,
	}
}

// Middleware returns HTTP middleware that checks for token-gated topics.
// If the topic uses the "token" monetization model, it verifies the
// X-App-Token header. For all other models (or no monetization), the
// request passes through unchanged.
func (tg *TokenGate) Middleware(next http.HandlerFunc) http.HandlerFunc {
	if tg == nil {
		return next
	}
	return func(w http.ResponseWriter, r *http.Request) {
		// A token requirement, like app pricing (payment_resolve.go), only
		// ever applies on a topic's own content route (isAppContentRoute,
		// content_route.go): GET or HEAD on /data or /data/subscribe. A node
		// route's ?topic= is irrelevant to what it serves, so a token-model
		// topic must never 401/403 /stats, /headers/tip or any other node
		// route just because the query string happens to name that topic.
		topic := r.URL.Query().Get("topic")
		if topic == "" || !isAppContentRoute(r) {
			next(w, r)
			return
		}

		mon, ruleErr := tg.resolver.ResolveChecked(topic)
		if ruleErr != nil {
			writeRuleUnavailable(w) // a read fault is never "no token required"
			return
		}
		if mon == nil || mon.Model != envelope.MonetizationToken {
			next(w, r)
			return
		}

		// This topic requires token authentication
		tokenHeader := r.Header.Get("X-App-Token")
		if tokenHeader == "" {
			writeError(w, http.StatusUnauthorized, "this topic requires X-App-Token credential")
			return
		}

		if err := tg.verifyToken(tokenHeader, topic, mon.AuthPubkey); err != nil {
			tg.logger.Debug("invalid app token", "error_class", netguard.ErrorClass(err))
			writeError(w, http.StatusForbidden, "invalid token")
			return
		}

		// Carry the validated topic and the key that issued the token as
		// request-context values — never a header, never "authenticated". A
		// validated token is a credential for token-model PUBLIC content on
		// exactly this topic, issued by exactly this key; it is read by
		// payment.go (toll skip) and by envelopeForRequest
		// (envelope_redaction.go), and it is NEVER consulted by
		// isAuthed/isOperatorToken.
		ctx := withAppTokenIssuer(withAppTokenTopic(r.Context(), topic), mon.AuthPubkey)
		next(w, r.WithContext(ctx))
	}
}

// verifyToken checks a credential against the expected pubkey.
// Format: <signature_hex>:<timestamp_unix>
// Signature covers: sha256(topic + ":" + timestamp_unix)
func (tg *TokenGate) verifyToken(token, topic, authPubkeyHex string) error {
	parts := strings.SplitN(token, ":", 2)
	if len(parts) != 2 {
		return fmt.Errorf("expected format: <signature_hex>:<timestamp_unix>")
	}
	sigHex := parts[0]
	timestampStr := parts[1]

	// Parse the auth pubkey
	pubBytes, err := hex.DecodeString(authPubkeyHex)
	if err != nil || len(pubBytes) != 33 {
		return fmt.Errorf("invalid auth pubkey in envelope metadata")
	}
	pub, err := ec.PublicKeyFromBytes(pubBytes)
	if err != nil {
		return fmt.Errorf("invalid auth pubkey: %w", err)
	}

	// Parse the signature
	sigBytes, err := hex.DecodeString(sigHex)
	if err != nil {
		return fmt.Errorf("invalid signature hex: %w", err)
	}
	sig, err := ec.FromDER(sigBytes)
	if err != nil {
		return fmt.Errorf("invalid DER signature: %w", err)
	}

	// Verify the message: sha256(topic + ":" + timestamp)
	message := topic + ":" + timestampStr
	digest := sha256.Sum256([]byte(message))

	if !sig.Verify(digest[:], pub) {
		return fmt.Errorf("signature verification failed")
	}

	// Check timestamp freshness
	var ts int64
	if _, err := fmt.Sscanf(timestampStr, "%d", &ts); err != nil {
		return fmt.Errorf("invalid timestamp: %w", err)
	}
	now := time.Now().Unix()
	if now-ts > int64(tg.validityWindow.Seconds()) || ts-now > 60 {
		return fmt.Errorf("token expired or too far in the future")
	}

	return nil
}
