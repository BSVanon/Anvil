package content

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strconv"
	"time"
)

type inscriptionNotFoundError struct {
	vout int
}

// Error is operator-log detail only; the public body is contentNotFoundBody.
func (e *inscriptionNotFoundError) Error() string {
	return fmt.Sprintf("no inscription found in output %d", e.vout)
}

// NotFoundMessage identifies a permanent content miss and returns the exact
// body the ordinary /content route uses for it.
func NotFoundMessage(err error) (string, bool) {
	var target *inscriptionNotFoundError
	if !errors.As(err, &target) {
		return "", false
	}
	return contentNotFoundBody, true
}

// ImmutableCacheControl is the Cache-Control value ServeContent sends for
// a txid-addressed outpoint — immutable, because the exact bytes at a
// given outpoint can never change. The gateway mechanism
// (internal/gateway's site handler) reuses this literal value for its own
// "/content/<txid>_<vout>" responses, so both paths stay byte-identical on
// this header without copying the string.
const ImmutableCacheControl = "public, max-age=86400, immutable"

// Inscription returns the parsed on-chain content at txid_vout — its bytes
// and declared content type — fetching and caching exactly as ServeContent
// does: the same txid check, the same fetchRawTx, the same cache (so a hit
// warmed by one caller serves the other). It has no http.ResponseWriter,
// so the gateway mechanism (internal/gateway) uses it to serve a custom
// domain's "/" and "/content/..." and to walk content scope's reference
// graph, all against the one cache this package already keeps warm.
//
// ctx is passed through to outside provider requests and fails fast when it
// has already ended.
func (s *Server) Inscription(ctx context.Context, txid string, vout int) (data []byte, contentType string, err error) {
	if err := ctx.Err(); err != nil {
		return nil, "", err
	}
	if len(txid) != 64 {
		return nil, "", fmt.Errorf("invalid txid")
	}
	if vout < 0 {
		return nil, "", fmt.Errorf("invalid vout")
	}
	voutStr := strconv.Itoa(vout)
	cacheKey := txid + "_" + voutStr

	s.mu.RLock()
	cached, ok := s.cache[cacheKey]
	s.mu.RUnlock()
	if ok && time.Since(cached.FetchedAt) < s.maxAge {
		return cached.Data, defaultContentType(cached.ContentType), nil
	}

	rawHex, err := s.fetchRawTx(ctx, txid)
	if err != nil {
		return nil, "", fmt.Errorf("fetch tx: %w", err)
	}

	insc, err := parseInscription(rawHex, voutStr)
	if err != nil {
		return nil, "", fmt.Errorf("%w: %w", &inscriptionNotFoundError{vout: vout}, err)
	}

	s.storeInscription(cacheKey, insc)

	return insc.Data, defaultContentType(insc.ContentType), nil
}

// ErrInscriptionTooLarge reports a size refusal by the bounded read.
var ErrInscriptionTooLarge = errors.New("inscription exceeds size cap")

// InscriptionWithin reads the local folder and outside HTTP providers under
// the caller's context and raw size cap before parsing the transaction.
func (s *Server) InscriptionWithin(ctx context.Context, txid string, vout int, maxTxBytes int64) ([]byte, string, error) {
	if len(txid) != 64 || vout < 0 {
		return nil, "", fmt.Errorf("invalid outpoint")
	}
	if maxTxBytes < 0 || maxTxBytes > (math.MaxInt64-3)/2 {
		return nil, "", fmt.Errorf("invalid transaction size cap")
	}
	rawHex, err := s.fetchRawTxLimited(ctx, txid, maxTxBytes)
	if err != nil {
		return nil, "", fmt.Errorf("fetch tx: %w", err)
	}
	insc, err := parseInscription(rawHex, strconv.Itoa(vout))
	if err != nil {
		return nil, "", fmt.Errorf("%w: %w", &inscriptionNotFoundError{vout: vout}, err)
	}
	return insc.Data, defaultContentType(insc.ContentType), nil
}

// defaultContentType mirrors serveInscription's fallback so every caller —
// ServeContent's HTTP response and Inscription's return value — treats a
// missing declared content type the same way.
func defaultContentType(ct string) string {
	if ct == "" {
		return "application/octet-stream"
	}
	return ct
}
