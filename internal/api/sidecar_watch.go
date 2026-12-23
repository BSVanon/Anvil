package api

import (
	"encoding/json"
	"io"
	"net/http"
	"sync"

	"github.com/BSVanon/Anvil/internal/addrcheck"
	"github.com/BSVanon/Anvil/internal/mempool"
	"github.com/BSVanon/Anvil/internal/sidecar"
)

// maxSidecarWatchAddresses is the most addresses one side-car entry may keep
// on the node's watch list through the watch scope. The operator's own
// watches are not counted against it.
const maxSidecarWatchAddresses = 100

const maxSidecarWatchBody = 1 << 16

// Fixed error codes of the scoped watch routes.
const (
	errSidecarWatchRequest     = "ERR_SIDECAR_WATCH_REQUEST"
	errSidecarWatchLimit       = "ERR_SIDECAR_WATCH_LIMIT"
	errSidecarWatchUnavailable = "ERR_SIDECAR_WATCH_UNAVAILABLE"
)

// sidecarWatches records which addresses each side-car entry claimed through
// the watch scope, and which the operator added on its own route, so the cap
// is counted per entry from its own claims alone, an entry removes only its
// own claims, and the node unwatches an address only when nobody is left who
// wants it. The sets live in memory like the watch list they mirror. One lock
// covers the sets and every watcher call made for them, on every path, so no
// two writers can interleave a claim with its watcher change.
type sidecarWatches struct {
	mu       sync.Mutex
	owners   map[string]map[[20]byte]string // entry name -> hash160 -> address
	operator map[[20]byte]struct{}          // added with the operator's own route
	// hook, set by tests only, is called with a stage name where a second
	// writer could interleave.
	hook func(stage string)
}

func (w *sidecarWatches) stage(name string) {
	if w.hook != nil {
		w.hook(name)
	}
}

func watchKey(address string) ([20]byte, bool) {
	var key [20]byte
	addr, err := addrcheck.ParseP2PKHAddress(address)
	if err != nil || len(addr.PublicKeyHash) != 20 {
		return key, false
	}
	copy(key[:], addr.PublicKeyHash)
	return key, true
}

// wantedLocked reports whether the operator or any entry still wants the address.
func (w *sidecarWatches) wantedLocked(key [20]byte) bool {
	if _, ok := w.operator[key]; ok {
		return true
	}
	for _, set := range w.owners {
		if _, ok := set[key]; ok {
			return true
		}
	}
	return false
}

// operatorAdd is the operator's POST /mempool/watch for one address. The
// watcher change and the bookkeeping share the lock, so a side-car's removal
// cannot slip between them and undo the add.
func (w *sidecarWatches) operatorAdd(watcher *mempool.Watcher, address string) error {
	w.stage("operator-add")
	w.mu.Lock()
	defer w.mu.Unlock()
	if err := watcher.Add(address); err != nil {
		return err
	}
	if key, ok := watchKey(address); ok {
		if w.operator == nil {
			w.operator = make(map[[20]byte]struct{})
		}
		w.operator[key] = struct{}{}
	}
	return nil
}

// operatorRemove is the operator's DELETE /mempool/watch for one address. The
// address is no longer watched, so every entry's claim on it ends too.
func (w *sidecarWatches) operatorRemove(watcher *mempool.Watcher, address string) {
	w.stage("operator-remove")
	w.mu.Lock()
	defer w.mu.Unlock()
	watcher.Remove(address)
	if key, ok := watchKey(address); ok {
		delete(w.operator, key)
		for _, set := range w.owners {
			delete(set, key)
		}
	}
}

// prune ends the claims of every entry that is not in holders, the entries
// that hold the watch scope now, and unwatches the addresses nobody else wants.
func (w *sidecarWatches) prune(watcher *mempool.Watcher, holders map[string]struct{}) {
	w.mu.Lock()
	defer w.mu.Unlock()
	for name, set := range w.owners {
		if _, ok := holders[name]; ok {
			continue
		}
		delete(w.owners, name)
		for key, address := range set {
			if !w.wantedLocked(key) {
				watcher.Remove(address)
			}
		}
	}
}

// watchRoute serves a scoped caller holding the watch scope with its own
// handler and everyone else with the operator's, unchanged.
func (s *Server) watchRoute(operator, scoped http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if scopedCallScope(r) == sidecar.ScopeWatch {
			scoped(w, r)
			return
		}
		operator(w, r)
	}
}

func scopedCallEntry(r *http.Request) string {
	if call, ok := r.Context().Value(sidecarCallKey{}).(scopedCallMarker); ok {
		return call.grant.Name()
	}
	return ""
}

// scopedCallHolds reports whether the scoped call's grant is still valid for scope.
func scopedCallHolds(r *http.Request, scope string) bool {
	call, ok := r.Context().Value(sidecarCallKey{}).(scopedCallMarker)
	return ok && call.grant.Valid(scope)
}

func watchRequestKeys(w http.ResponseWriter, r *http.Request) (keys [][20]byte, addresses []string, ok bool) {
	var req struct {
		Addresses []string `json:"addresses"`
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, maxSidecarWatchBody+1))
	if err != nil || len(body) > maxSidecarWatchBody || json.Unmarshal(body, &req) != nil || len(req.Addresses) == 0 ||
		len(req.Addresses) > maxSidecarWatchAddresses {
		writeCodedError(w, http.StatusBadRequest, errSidecarWatchRequest, "invalid watch request")
		return nil, nil, false
	}
	seen := make(map[[20]byte]struct{}, len(req.Addresses))
	for _, address := range req.Addresses {
		key, valid := watchKey(address)
		if !valid {
			writeCodedError(w, http.StatusBadRequest, errSidecarWatchRequest, "invalid watch request")
			return nil, nil, false
		}
		if _, dup := seen[key]; dup {
			continue
		}
		seen[key] = struct{}{}
		keys, addresses = append(keys, key), append(addresses, address)
	}
	return keys, addresses, true
}

// handleSidecarAddWatch is POST /mempool/watch for the watch scope. The whole
// request is refused, adding nothing, when an address does not parse or the
// entry's own claims would pass the cap. The answer depends on the entry's
// claims alone, never on what the operator or another entry watches.
func (s *Server) handleSidecarAddWatch(w http.ResponseWriter, r *http.Request) {
	entry := scopedCallEntry(r)
	if s.watcher == nil {
		writeCodedError(w, http.StatusServiceUnavailable, errSidecarWatchUnavailable, "address watching is not enabled")
		return
	}
	keys, addresses, ok := watchRequestKeys(w, r)
	if !ok {
		return
	}
	state := &s.sidecarWatch
	state.stage("add-authorized")
	defer state.stage("add-done")
	state.mu.Lock()
	defer state.mu.Unlock()
	// The call was authorized before this lock. An entry removed or stripped of
	// the scope since has been pruned already, so a claim added now would
	// outlive it: confirm the grant under the lock the prune also takes.
	if !scopedCallHolds(r, sidecar.ScopeWatch) {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"status": "error", "code": "ERR_SIDECAR_AUTH"})
		return
	}
	mine := state.owners[entry]
	fresh := 0
	for _, key := range keys {
		if _, held := mine[key]; !held {
			fresh++
		}
	}
	if len(mine)+fresh > maxSidecarWatchAddresses {
		writeCodedError(w, http.StatusUnprocessableEntity, errSidecarWatchLimit, "watch limit reached")
		return
	}
	if state.owners == nil {
		state.owners = make(map[string]map[[20]byte]string)
	}
	if mine == nil {
		mine = make(map[[20]byte]string)
		state.owners[entry] = mine
	}
	for i, key := range keys {
		if _, held := mine[key]; held {
			continue
		}
		if !s.watcher.Has(addresses[i]) && s.watcher.Add(addresses[i]) != nil {
			continue // parsed above; cannot fail
		}
		mine[key] = addresses[i]
	}
	writeJSON(w, http.StatusOK, map[string]any{"added": len(keys), "watching": len(mine)})
}

// handleSidecarRemoveWatch is DELETE /mempool/watch for the watch scope: it
// ends only this entry's own claims. The address stays watched while the
// operator or another entry still wants it.
func (s *Server) handleSidecarRemoveWatch(w http.ResponseWriter, r *http.Request) {
	entry := scopedCallEntry(r)
	if s.watcher == nil {
		writeCodedError(w, http.StatusServiceUnavailable, errSidecarWatchUnavailable, "address watching is not enabled")
		return
	}
	keys, addresses, ok := watchRequestKeys(w, r)
	if !ok {
		return
	}
	state := &s.sidecarWatch
	state.mu.Lock()
	defer state.mu.Unlock()
	mine, removed := state.owners[entry], 0
	for i, key := range keys {
		if _, held := mine[key]; !held {
			continue
		}
		delete(mine, key)
		removed++
		state.stage("claim-ended")
		if !state.wantedLocked(key) {
			s.watcher.Remove(addresses[i])
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"removed": removed, "watching": len(mine)})
}

// pruneSidecarWatches installs the registry hook that ends an entry's claims
// when the entry is removed or no longer holds the watch scope.
func (s *Server) pruneSidecarWatches(registry *sidecar.Registry) {
	registry.OnScopeHolders(sidecar.ScopeWatch, func(holders map[string]struct{}) {
		if s.watcher != nil {
			s.sidecarWatch.prune(s.watcher, holders)
		}
	})
}
