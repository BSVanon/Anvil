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
	policy       *servePolicy
}

// RefuseMapFetch writes the scope refusal for an upstream directory-map miss.
func (p DirectoryPointer) RefuseMapFetch(w http.ResponseWriter) bool {
	if p.Versioned && p.policy != nil && p.policy.mode == ServeScoped {
		p.policy.refuseVersion(w)
		return true
	}
	return p.RefuseMemberFetch(w)
}

// RefuseMemberFetch writes the plain outpoint scope refusal for an upstream miss.
func (p DirectoryPointer) RefuseMemberFetch(w http.ResponseWriter) bool {
	if p.policy == nil || p.policy.mode != ServeScoped {
		return false
	}
	p.policy.refusePlain(w)
	return true
}

// ResolveDirectoryPointer applies the same locator parsing, version lookup and
// content-mode gate as ServeContent, without fetching the inscription body.
func (s *Server) ResolveDirectoryPointer(w http.ResponseWriter, r *http.Request, raw string) (DirectoryPointer, bool) {
	locator, seq, versioned, err := parseContentPointer(r, raw)
	if err != nil {
		http.Error(w, "invalid seq: want -1 or a version number", http.StatusBadRequest)
		return DirectoryPointer{}, false
	}
	policy := s.policy.Load()
	if versioned {
		return s.resolveDirectoryVersion(w, locator, seq, policy)
	}
	if locator == "" {
		http.Error(w, "missing origin", http.StatusBadRequest)
		return DirectoryPointer{}, false
	}
	outpoint, ok := gateOutpoint(w, locator, policy)
	if !ok {
		return DirectoryPointer{}, false
	}
	return DirectoryPointer{Outpoint: outpoint, CacheControl: ImmutableCacheControl, policy: policy}, true
}

func (s *Server) resolveDirectoryVersion(w http.ResponseWriter, rawLocator string, seq int, policy *servePolicy) (DirectoryPointer, bool) {
	resolved, hook, ok := s.resolveVersion(w, rawLocator, seq, policy)
	if !ok {
		return DirectoryPointer{}, false
	}
	return DirectoryPointer{
		Outpoint: resolved.ContentOutpoint, CacheControl: versionCacheControl(hook, resolved, seq),
		Origin: resolved.Origin, OrdSeq: resolved.Seq, Versioned: true, policy: policy,
	}, true
}

// GateOutpoint applies the plain /content/<outpoint> content-mode gate and
// returns the normalized outpoint. A refusal is written exactly by that gate.
func (s *Server) GateOutpoint(w http.ResponseWriter, raw string) (string, bool) {
	return gateOutpoint(w, raw, s.policy.Load())
}

func gateOutpoint(w http.ResponseWriter, raw string, p *servePolicy) (string, bool) {
	outpoint, ok := versionOrigin(raw)
	if !ok {
		http.Error(w, "invalid txid", http.StatusBadRequest)
		return "", false
	}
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
