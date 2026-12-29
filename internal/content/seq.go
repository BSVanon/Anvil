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

	"github.com/BSVanon/Anvil/internal/netguard"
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

// ResolveOrigin returns the first outpoint in locator's tracked version chain.
// An otherwise valid untracked locator is its own origin.
func (s *Server) ResolveOrigin(rawLocator string) (string, bool) {
	locator, ok := versionOrigin(rawLocator)
	if !ok {
		return "", false
	}
	h := s.versions.Load()
	if h == nil {
		return locator, true
	}
	resolved, err := h.r.ResolveVersionAt(locator, 0)
	if err != nil || resolved.Origin == "" {
		return locator, true
	}
	origin, ok := versionOrigin(resolved.Origin)
	if !ok {
		return locator, true
	}
	return origin, true
}

// serveVersion answers both /content/<locator>?seq=N and
// /content/<locator>:N. N is relative to locator.
func (s *Server) serveVersion(w http.ResponseWriter, r *http.Request, rawLocator string, seq int, directoryRedirect bool) {
	policy := s.policy.Load()
	resolved, h, ok := s.resolveVersion(w, rawLocator, seq, policy)
	if !ok {
		return
	}
	txid, vout, _ := strings.Cut(resolved.ContentOutpoint, "_")
	insc, status, err := s.inscriptionAt(r.Context(), txid, vout)
	if err != nil {
		fallback := "inscription not found"
		if status >= http.StatusInternalServerError {
			fallback = "fetch failed"
			slog.Warn("content version fetch failed", "error_class", netguard.ErrorClass(err))
			if policy != nil && policy.mode == ServeScoped {
				policy.refuseVersion(w)
				return
			}
		} else {
			slog.Debug("content version inscription not found", "error_class", netguard.ErrorClass(err))
		}
		if status == http.StatusNotFound {
			writeContentNotFound(w, status)
		} else {
			http.Error(w, publicerr.Message(err, fallback), status)
		}
		return
	}
	w.Header().Set("Cache-Control", versionCacheControl(h, resolved, seq))
	w.Header().Set(OriginHeader, resolved.Origin)
	w.Header().Set(OutpointHeader, resolved.Outpoint)
	w.Header().Set(OrdSeqHeader, strconv.Itoa(resolved.Seq))
	w.Header().Set("Access-Control-Allow-Origin", "*")
	expose := OriginHeader + ", " + OutpointHeader + ", " + OrdSeqHeader
	if prev := w.Header().Get("Access-Control-Expose-Headers"); prev != "" {
		expose = prev + ", " + expose
	}
	w.Header().Set("Access-Control-Expose-Headers", expose)
	if directoryRedirect && redirectDirectoryIndex(w, r, defaultContentType(insc.ContentType)) {
		return
	}
	w.Header().Set("Content-Type", defaultContentType(insc.ContentType))
	writeCounted(w, r, insc.Data)
}

func (s *Server) resolveVersion(w http.ResponseWriter, rawLocator string, seq int, p *servePolicy) (VersionLocation, *versionHook, bool) {
	locator, ok := versionOrigin(rawLocator)
	if !ok {
		http.Error(w, "invalid origin", http.StatusBadRequest)
		return VersionLocation{}, nil, false
	}
	// [content] serve, when not "all" (serve_gate.go): "off" refuses before
	// any lookup; "scoped" checks the version a lookup resolves to before any
	// fetch, and masks upstream failures with the scope refusal.
	if p != nil && p.mode != ServeScoped {
		p.refuseVersion(w)
		return VersionLocation{}, nil, false
	}
	h := s.versions.Load()
	if h == nil {
		http.Error(w, publicerr.Message(ErrNotTracked, "origin not tracked"), http.StatusNotFound)
		return VersionLocation{}, nil, false
	}
	resolved, err := h.r.ResolveVersionAt(locator, seq)
	if err != nil && p != nil && !p.admitsLocator(locator) {
		p.refuseVersion(w)
		return VersionLocation{}, nil, false
	}
	switch {
	case errors.Is(err, ErrCurrentVersionUnavailable):
		if p != nil {
			slog.Warn("content pinned version unavailable", "error_class", netguard.ErrorClass(err))
			p.refuseVersion(w)
		} else {
			http.Error(w, publicerr.Message(err, "pinned version unavailable"), http.StatusServiceUnavailable)
		}
		return VersionLocation{}, nil, false
	case errors.Is(err, ErrNotTracked), errors.Is(err, ErrNoVersion):
		slog.Debug("content version not found", "error_class", netguard.ErrorClass(err))
		http.Error(w, publicerr.Message(err, "version not found"), http.StatusNotFound)
		return VersionLocation{}, nil, false
	case err != nil:
		slog.Warn("content version lookup failed", "error_class", netguard.ErrorClass(err))
		if p != nil {
			p.refuseVersion(w)
		} else {
			http.Error(w, "version lookup failed", http.StatusBadGateway)
		}
		return VersionLocation{}, nil, false
	}
	if p != nil && !p.allowsVersion(resolved.Origin, resolved.ContentOutpoint) {
		p.refuseVersion(w)
		return VersionLocation{}, nil, false
	}
	return resolved, h, true
}

func versionCacheControl(h *versionHook, resolved VersionLocation, seq int) string {
	switch {
	case seq == -1:
		return "no-store"
	case resolved.Immutable:
		return VersionImmutableCacheControl
	default:
		return versionShortCacheControl(h)
	}
}

func versionShortCacheControl(h *versionHook) string {
	return fmt.Sprintf("public, max-age=%d", int(h.shortMaxAge.Seconds()))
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
	seq, err = ParseVersionSequence(raw[i+1:])
	if err != nil {
		return "", 0, true, errors.New("invalid version sequence")
	}
	return raw[:i], seq, true, nil
}

// ParseVersionSequence parses the one sequence grammar shared by API and site
// content routes: -1 for latest, or an unsigned 32-bit version number.
func ParseVersionSequence(raw string) (int, error) {
	if raw == "-1" {
		return -1, nil
	}
	n, err := strconv.ParseUint(raw, 10, 32)
	if err != nil {
		return 0, err
	}
	return int(n), nil
}

// parseContentPointer is the one parser used by both the body and directory
// /content routes. It deliberately keeps pointer syntax independent of whether
// the caller will fetch bytes or traverse a site map.
func parseContentPointer(r *http.Request, raw string) (locator string, seq int, versioned bool, err error) {
	locator, seq, versioned, err = SplitVersionLocator(raw)
	if err != nil || (versioned && r.URL.Query().Has("seq")) {
		return "", 0, false, errors.New("invalid version sequence")
	}
	if versioned || !r.URL.Query().Has("seq") {
		return locator, seq, versioned, nil
	}
	seq, err = ParseVersionSequence(r.URL.Query().Get("seq"))
	if err != nil {
		return "", 0, false, errors.New("invalid version sequence")
	}
	return raw, seq, true, nil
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
