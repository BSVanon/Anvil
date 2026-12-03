package content

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/BSVanon/Anvil/internal/publicerr"
)

// The mirror headers a versioned response carries: the origin asked for
// and the exact outpoint served. The gateway's site handler sends the same
// two.
const (
	OriginHeader   = "X-Origin"
	OutpointHeader = "X-Outpoint"
	OrdSeqHeader   = "X-Ord-Seq"
	// VersionImmutableCacheControl is used only after a tracked location is
	// mined at least six blocks deep on the node's best chain.
	VersionImmutableCacheControl = "public, max-age=31536000, immutable"
)

var (
	// ErrNotTracked is a VersionResolver's answer for an origin this node
	// does not track.
	ErrNotTracked = publicerr.New("origin not tracked by this node")
	// ErrNoVersion is its answer for a version number the origin does not
	// have (yet).
	ErrNoVersion = publicerr.New("no such version of this origin")
	// ErrCurrentVersionUnavailable means a local serving policy selected a
	// current version that cannot presently be proven. It is a fail-closed 503.
	ErrCurrentVersionUnavailable = publicerr.New("pinned version unavailable")
)

// VersionResolver resolves a tracked origin's spend locations: seq 0 is the
// origin, N is the Nth spend that has a resulting location, and -1 is the
// current location. contentOutpoint is the most recent inscription at or
// before that location. pending reports a location not yet mined.
type VersionResolver interface {
	ResolveVersion(origin string, seq int) (outpoint, contentOutpoint string, pending bool, err error)
	ResolveVersionAt(locator string, relativeSeq int) (VersionLocation, error)
}

// VersionLocation is one resolved location. Seq is counted from Origin even
// when the request started at a later locator. Immutable is true only when
// the location is mined at least six blocks deep on the best chain.
type VersionLocation struct {
	Origin          string
	Outpoint        string
	ContentOutpoint string
	Seq             int
	Pending         bool
	Immutable       bool
}

type versionHook struct {
	r           VersionResolver
	shortMaxAge time.Duration
}

// SetVersions makes the query and path sequence forms answer from r.
// shortMaxAge is used for pending, shallow, or not-provably-deep locations.
// Without r every sequence request answers that this node does not track the
// origin.
func (s *Server) SetVersions(r VersionResolver, shortMaxAge time.Duration) {
	if r == nil {
		s.versions.Store(nil)
		return
	}
	s.versions.Store(&versionHook{r: r, shortMaxAge: shortMaxAge})
}

// serveVersion answers both /content/<locator>?seq=N and
// /content/<locator>:N. N is relative to locator.
func (s *Server) serveVersion(w http.ResponseWriter, r *http.Request, rawLocator string, seq int) {
	locator, ok := versionOrigin(rawLocator)
	if !ok {
		http.Error(w, "invalid origin", http.StatusBadRequest)
		return
	}
	// [content] serve, when not "all" (serve_gate.go): "off" refuses before
	// any lookup; "scoped" checks the version a lookup resolves to before any
	// fetch, and answers a failed lookup for a locator it does not serve as
	// it answers an origin this node does not track.
	p := s.policy.Load()
	if p != nil && p.mode != ServeScoped {
		p.refuseVersion(w)
		return
	}
	h := s.versions.Load()
	if h == nil {
		http.Error(w, publicerr.Message(ErrNotTracked, "origin not tracked"), http.StatusNotFound)
		return
	}
	resolved, err := h.r.ResolveVersionAt(locator, seq)
	if errors.Is(err, ErrCurrentVersionUnavailable) {
		http.Error(w, publicerr.Message(err, "pinned version unavailable"), http.StatusServiceUnavailable)
		return
	}
	if err != nil && p != nil && !p.admitsLocator(locator) {
		p.refuseVersion(w)
		return
	}
	switch {
	case errors.Is(err, ErrNotTracked), errors.Is(err, ErrNoVersion):
		slog.Debug("content version not found", "error", err)
		http.Error(w, publicerr.Message(err, "version not found"), http.StatusNotFound)
		return
	case err != nil:
		slog.Warn("content version lookup failed", "error", err)
		http.Error(w, "version lookup failed", http.StatusBadGateway)
		return
	}
	if p != nil && !p.allowsVersion(resolved.Origin, resolved.ContentOutpoint) {
		p.refuseVersion(w)
		return
	}
	txid, vout, _ := strings.Cut(resolved.ContentOutpoint, "_")
	insc, status, err := s.inscriptionAt(r.Context(), txid, vout)
	if err != nil {
		fallback := "inscription not found"
		if status >= http.StatusInternalServerError {
			fallback = "fetch failed"
			slog.Warn("content version fetch failed", "error", err)
		} else {
			slog.Debug("content version inscription not found", "error", err)
		}
		if status == http.StatusNotFound {
			writeContentNotFound(w, status, vout)
		} else {
			http.Error(w, publicerr.Message(err, fallback), status)
		}
		return
	}
	w.Header().Set("Content-Type", defaultContentType(insc.ContentType))
	switch {
	case seq == -1:
		w.Header().Set("Cache-Control", "no-store")
	case resolved.Immutable:
		w.Header().Set("Cache-Control", VersionImmutableCacheControl)
	default:
		w.Header().Set("Cache-Control", fmt.Sprintf("public, max-age=%d", int(h.shortMaxAge.Seconds())))
	}
	w.Header().Set(OriginHeader, resolved.Origin)
	w.Header().Set(OutpointHeader, resolved.Outpoint)
	w.Header().Set(OrdSeqHeader, strconv.Itoa(resolved.Seq))
	w.Header().Set("Access-Control-Allow-Origin", "*")
	expose := OriginHeader + ", " + OutpointHeader + ", " + OrdSeqHeader
	if prev := w.Header().Get("Access-Control-Expose-Headers"); prev != "" {
		expose = prev + ", " + expose
	}
	w.Header().Set("Access-Control-Expose-Headers", expose)
	writeCounted(w, r, insc.Data)
}

// SplitVersionLocator separates the optional :seq suffix accepted beside the
// seq query form. It does not validate the outpoint portion.
func SplitVersionLocator(raw string) (locator string, seq int, hasSeq bool, err error) {
	i := strings.LastIndexByte(raw, ':')
	if i < 0 {
		return raw, 0, false, nil
	}
	if i == 0 || i == len(raw)-1 || strings.ContainsRune(raw[:i], ':') {
		return "", 0, true, errors.New("invalid version locator")
	}
	seq, err = strconv.Atoi(raw[i+1:])
	if err != nil || seq < -1 {
		return "", 0, true, errors.New("invalid version sequence")
	}
	return raw[:i], seq, true, nil
}

// versionOrigin normalizes a path's "txid" or "txid_vout" to "txid_vout".
func versionOrigin(raw string) (string, bool) {
	txid, vout, hasVout := strings.Cut(raw, "_")
	if !hasVout {
		vout = "0"
	}
	if len(txid) != 64 {
		return "", false
	}
	if _, err := hex.DecodeString(txid); err != nil {
		return "", false
	}
	n, err := strconv.ParseUint(vout, 10, 32)
	if err != nil {
		return "", false
	}
	return strings.ToLower(txid) + "_" + strconv.FormatUint(n, 10), true
}

// inscriptionAt is ServeContent's cache, fetch and parse for one outpoint,
// with the status ServeContent answers each failure with.
func (s *Server) inscriptionAt(ctx context.Context, txid, vout string) (*inscription, int, error) {
	key := txid + "_" + vout
	s.mu.RLock()
	cached, ok := s.cache[key]
	s.mu.RUnlock()
	if ok && time.Since(cached.FetchedAt) < s.maxAge {
		return cached.inscription, http.StatusOK, nil
	}
	rawHex, err := s.fetchRawTx(ctx, txid)
	if err != nil {
		return nil, http.StatusBadGateway, fmt.Errorf("fetch tx: %w", err)
	}
	insc, err := parseInscription(rawHex, vout)
	if err != nil {
		return nil, http.StatusNotFound, fmt.Errorf("parse inscription: %w", err)
	}
	s.storeInscription(key, insc)
	return insc, http.StatusOK, nil
}

// RawTx returns txid's raw transaction through the content fetch path:
// the block cache, a P2P fetch, then WhatsOnChain, each answer checked to
// hash to txid. Outside provider requests and pacing waits honor ctx.
func (s *Server) RawTx(ctx context.Context, txid string) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if len(txid) != 64 {
		return nil, fmt.Errorf("invalid txid")
	}
	rawHex, err := s.fetchRawTx(ctx, strings.ToLower(txid))
	if err != nil {
		return nil, err
	}
	return hex.DecodeString(strings.TrimSpace(rawHex))
}
