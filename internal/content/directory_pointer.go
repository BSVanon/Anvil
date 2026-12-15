package content

import (
	"net/http"
	"strings"
)

// DirectoryPointer is the resolved inscription and cache policy for an ORDFS
// directory request. Outpoint names the inscription bytes, not a later plain
// spend location whose response may inherit those bytes.
type DirectoryPointer struct {
	Outpoint     string
	CacheControl string
	Origin       string
	OrdSeq       int
	Versioned    bool
}

// ResolveDirectoryPointer applies the same locator parsing, version lookup and
// content-mode gate as ServeContent, without fetching the inscription body.
func (s *Server) ResolveDirectoryPointer(w http.ResponseWriter, r *http.Request, raw string) (DirectoryPointer, bool) {
	locator, seq, versioned, err := parseContentPointer(r, raw)
	if err != nil {
		http.Error(w, "invalid seq: want -1 or a version number", http.StatusBadRequest)
		return DirectoryPointer{}, false
	}
	if versioned {
		return s.resolveDirectoryVersion(w, locator, seq)
	}
	if locator == "" {
		http.Error(w, "missing origin", http.StatusBadRequest)
		return DirectoryPointer{}, false
	}
	outpoint, ok := s.GateOutpoint(w, locator)
	if !ok {
		return DirectoryPointer{}, false
	}
	return DirectoryPointer{Outpoint: outpoint, CacheControl: ImmutableCacheControl}, true
}

func (s *Server) resolveDirectoryVersion(w http.ResponseWriter, rawLocator string, seq int) (DirectoryPointer, bool) {
	resolved, hook, ok := s.resolveVersion(w, rawLocator, seq)
	if !ok {
		return DirectoryPointer{}, false
	}
	return DirectoryPointer{
		Outpoint: resolved.ContentOutpoint, CacheControl: versionCacheControl(hook, resolved, seq),
		Origin: resolved.Origin, OrdSeq: resolved.Seq, Versioned: true,
	}, true
}

// GateOutpoint applies the plain /content/<outpoint> content-mode gate and
// returns the normalized outpoint. A refusal is written exactly by that gate.
func (s *Server) GateOutpoint(w http.ResponseWriter, raw string) (string, bool) {
	outpoint, ok := versionOrigin(raw)
	if !ok {
		http.Error(w, "invalid txid", http.StatusBadRequest)
		return "", false
	}
	p := s.policy.Load()
	if p == nil {
		return outpoint, true
	}
	txid, vout, _ := strings.Cut(outpoint, "_")
	txid, vout, ok = p.gatePlain(w, txid, vout)
	if !ok {
		return "", false
	}
	return txid + "_" + vout, true
}
