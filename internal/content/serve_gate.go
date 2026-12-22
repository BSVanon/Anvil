package content

import (
	"net/http"
	"strings"
	"sync/atomic"

	"github.com/BSVanon/Anvil/internal/publicerr"
)

// ServeMode is [content] serve: which on-chain content the node's API
// /content routes answer with. It governs ServeContent only. Inscription and
// RawTx, which the gateway's site hosts and version tracking use, are never
// gated by it.
type ServeMode string

// The three modes. ServeAll is the default.
const (
	// ServeAll serves any outpoint, exactly as before the switch existed:
	// no policy is installed at all.
	ServeAll ServeMode = "all"
	// ServeScoped serves an outpoint only when its transaction is in the
	// local tx folder or the ScopeIndex holds it.
	ServeScoped ServeMode = "scoped"
	// ServeOff serves none.
	ServeOff ServeMode = "off"
)

// ScopeIndex is what a scoped node serves from besides its tx folder: the
// union of every allowed origin's content scope, built ahead of requests
// (internal/gateway's ScopeIndex). Its methods are called on the request
// path, so they must only read what is already built — never fetch, scan or
// block on a scan.
type ScopeIndex interface {
	// Has reports whether a normalized "txid_vout" outpoint is in the scope
	// of an allowed origin.
	Has(outpoint string) bool
	// HasOrigin reports whether origin is an allowed origin within the
	// index's origin cap, so that every version of it may be served. The
	// outpoint cap never removes one: versions take no room in the index.
	HasOrigin(origin string) bool
	// Status reports the index's progress, for /status and /stats.
	Status() IndexStatus
}

// IndexStatus is a ScopeIndex's progress. Warm is false until every allowed
// origin's scope has been scanned (or refused at the index cap) for its
// current version.
type IndexStatus struct {
	Warm              bool
	Origins           int // allowed origins listed
	OriginsScanned    int // origins whose scope is indexed for their latest version
	OriginsIncomplete int // of those, scans that hit a fetch error or timeout
	OriginsRefused    int // origins refused at the origin or outpoint cap
	Outpoints         int // outpoints in the index
	OutpointsCap      int
}

// servePolicy is an installed "scoped" or "off" switch.
type servePolicy struct {
	mode    ServeMode
	index   ScopeIndex      // scoped only
	folder  *folderAdmitter // scoped only; admits nothing without a tx folder
	refused atomic.Int64
}

// SetServePolicy installs [content] serve. ServeAll (or "") removes any
// policy, leaving ServeContent exactly as it was before the switch existed.
// ServeScoped needs index, and admits the tx folder that SetTxFolder set, so
// call it after SetTxFolder. Any other mode refuses everything.
func (s *Server) SetServePolicy(mode ServeMode, index ScopeIndex) {
	switch mode {
	case "", ServeAll:
		s.policy.Store(nil)
		return
	case ServeScoped:
		if index != nil {
			s.policy.Store(&servePolicy{mode: ServeScoped, index: index, folder: newFolderAdmitter(s.txFolder)})
			return
		}
	}
	s.policy.Store(&servePolicy{mode: ServeOff})
}

// ServeMode reports the current serving mode without collecting index status.
func (s *Server) ServeMode() ServeMode {
	if policy := s.policy.Load(); policy != nil {
		return policy.mode
	}
	return ServeAll
}

// ServeStatus is the installed switch's state for /status and /stats: its
// mode, the requests it refused and, scoped, the index's progress. It is
// nil under ServeAll, so a default node's status carries no new field.
func (s *Server) ServeStatus() map[string]interface{} {
	p := s.policy.Load()
	if p == nil {
		return nil
	}
	out := map[string]interface{}{"serve": string(p.mode), "refused": p.refused.Load()}
	if p.mode != ServeScoped {
		return out
	}
	st := p.index.Status()
	out["index"] = "warming"
	if st.Warm {
		out["index"] = "ready"
	}
	out["origins"] = st.Origins
	out["origins_scanned"] = st.OriginsScanned
	out["origins_incomplete"] = st.OriginsIncomplete
	out["origins_refused"] = st.OriginsRefused
	out["outpoints"] = st.Outpoints
	out["outpoints_cap"] = st.OutpointsCap
	return out
}

// allows reports whether a scoped node may serve outpoint, a normalized
// "txid_vout": the index holds it (a map lookup), or its transaction is in
// the tx folder (one stat, and a read only when the file is new or changed).
func (p *servePolicy) allows(outpoint string) bool {
	if p.mode != ServeScoped {
		return false
	}
	if p.index.Has(outpoint) {
		return true
	}
	txid, _, _ := strings.Cut(outpoint, "_")
	return p.folder.admits(txid)
}

// admitsLocator reports whether a scoped node answers a failed version
// lookup for locator with the lookup's own error: locator is an allowed
// origin, whose versions it serves anyway, or an outpoint it serves. Any
// other locator gets refuseVersion, so a lookup's error never tells a
// caller anything about an origin the node does not serve.
func (p *servePolicy) admitsLocator(locator string) bool {
	return p.mode == ServeScoped && (p.index.HasOrigin(locator) || p.allows(locator))
}

// allowsVersion reports whether a resolved version may be served: every
// version of an allowed origin is in its scope, and any other content
// outpoint must be allowed on its own.
func (p *servePolicy) allowsVersion(origin, contentOutpoint string) bool {
	if p.mode != ServeScoped {
		return false
	}
	if o, ok := versionOrigin(origin); ok && p.index.HasOrigin(o) {
		return true
	}
	c, ok := versionOrigin(contentOutpoint)
	return ok && p.allows(c)
}

// gatePlain applies the policy to the plain /content/<txid>[_<vout>] form.
// It normalizes the outpoint exactly as the sequence forms do (versionOrigin:
// 64 hex characters, lower-cased, and a decimal vout that fits 32 bits) and
// hands back the normalized txid and vout, so the outpoint served is the
// outpoint checked. A request that is not an outpoint gets the 400 a short
// txid already gets. A refused one gets, byte for byte, the 404 the route
// gives an outpoint whose transaction carries no inscription there.
func (p *servePolicy) gatePlain(w http.ResponseWriter, txid, vout string) (string, string, bool) {
	outpoint, ok := versionOrigin(txid + "_" + vout)
	if !ok {
		http.Error(w, "invalid txid", http.StatusBadRequest)
		return "", "", false
	}
	normTxid, normVout, _ := strings.Cut(outpoint, "_")
	if !p.allows(outpoint) {
		p.refusePlain(w)
		return "", "", false
	}
	return normTxid, normVout, true
}

func (p *servePolicy) refusePlain(w http.ResponseWriter) {
	p.refused.Add(1)
	writeContentNotFound(w, http.StatusNotFound)
}

// refuseVersion answers a refused sequence request exactly as serveVersion
// answers an origin this node does not track.
func (p *servePolicy) refuseVersion(w http.ResponseWriter) {
	p.refused.Add(1)
	http.Error(w, publicerr.Message(ErrNotTracked, "origin not tracked"), http.StatusNotFound)
}
