package api

import (
	"bytes"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/BSVanon/Anvil/internal/headers"
	"github.com/BSVanon/Anvil/internal/overlay/health"
	"github.com/BSVanon/Anvil/internal/spv"
	"github.com/BSVanon/Anvil/internal/version"
	"github.com/libsv/go-p2p/wire"
)

// MaxHeadersRange is the maximum number of headers returnable from
// /headers/range in a single request (50 × 80 B = 4 KB body cap).
const MaxHeadersRange = 50

// --- Status & Headers ---

func (s *Server) handleStatus(w http.ResponseWriter, r *http.Request) {
	headersInfo, warnings := s.buildHeaderStatus()
	resp := map[string]interface{}{
		"node":    s.nodeName,
		"version": version.Version,
		"headers": headersInfo,
	}
	if s.identityPub != "" {
		resp["identity_key"] = s.identityPub
	}
	if spvInfo, spvWarnings := s.buildSPVStatus(); len(spvInfo) > 0 {
		resp["spv"] = spvInfo
		warnings = append(warnings, spvWarnings...)
	}
	if s.gossipMgr != nil {
		mesh := map[string]interface{}{
			"peers": s.gossipMgr.PeerCount(),
		}
		if recent := s.gossipMgr.RecentConnections(5); len(recent) > 0 {
			mesh["recent_connections"] = recent
		}
		resp["mesh"] = mesh
		if s.gossipMgr.PeerCount() == 0 {
			warnings = append(warnings, "mesh has zero connected peers")
		}
	}
	// Run all registered subsystem health checks
	for _, hc := range s.healthChecks {
		if msg := hc.Check(); msg != "" {
			warnings = append(warnings, msg)
		}
	}
	// Overlay lookup-notify error rate — the node flags its own indexing
	// failures (e.g. the V1-BEEF parse bug) via /status + `anvil doctor`,
	// instead of them only landing in logs nobody watches until an outsider does.
	oh := health.Default.Snapshot()
	resp["overlay_health"] = oh
	if cs := s.contentServer.ServeStatus(); cs != nil { // [content] serve, when not "all"
		resp["content"] = cs
	}
	if oh.RecentTotal > 0 {
		warnings = append(warnings, fmt.Sprintf("%d overlay lookup-notify error(s) in the last hour", oh.RecentTotal))
	}
	if counters := s.spendWatchCounters(); counters != nil {
		resp["spend_watch"] = counters
	}
	if len(warnings) > 0 {
		resp["warnings"] = warnings
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handleStats(w http.ResponseWriter, r *http.Request) {
	headersInfo, warnings := s.buildHeaderStatus()
	stats := map[string]interface{}{
		"node":    s.nodeName,
		"version": version.Version,
		"headers": headersInfo,
	}

	if s.envelopeStore != nil {
		// openRead admits an unauthenticated or paying caller too (not just
		// the operator) — show the public-only view by default; only the
		// operator sees the full aggregate. The ephemeral/durable totals
		// must use the SAME filter as topics: an unfiltered total next to a
		// public-only topic map lets a caller recover the private count by
		// subtraction (durable+ephemeral minus the topic sum), which is
		// just as much a leak as naming the topic directly.
		topics := s.envelopeStore.PublicTopics()
		ephemeral := s.envelopeStore.PublicCountEphemeral()
		durable := s.envelopeStore.PublicCountDurable()
		if s.isAuthed(r) {
			topics = s.envelopeStore.Topics()
			ephemeral = s.envelopeStore.CountEphemeral()
			durable = s.envelopeStore.CountDurable()
		}
		stats["envelopes"] = map[string]interface{}{
			"ephemeral": ephemeral,
			"durable":   durable,
			"topics":    topics,
		}
	}

	if s.gossipMgr != nil {
		mesh := map[string]interface{}{
			"peers":     s.gossipMgr.PeerCount(),
			"peer_list": s.gossipMgr.PeerList(),
			// Cumulative since boot — see internal/gossip/status.go.
			"dedup_evictions":    s.gossipMgr.DedupEvictions(),
			"duplicate_arrivals": s.gossipMgr.DuplicateArrivals(),
			"catchup_truncated":  s.gossipMgr.CatchupTruncated(),
			"send_dropped":       s.gossipMgr.SendDropped(),
		}
		if recent := s.gossipMgr.RecentConnections(10); len(recent) > 0 {
			mesh["recent_connections"] = recent
		}
		stats["mesh"] = mesh
		if s.gossipMgr.PeerCount() == 0 {
			warnings = append(warnings, "mesh has zero connected peers")
		}
	}

	if s.overlayDir != nil {
		stats["overlay"] = map[string]interface{}{
			"ship_count": s.overlayDir.CountSHIP(),
		}
	}

	if s.bondChecker != nil && s.bondChecker.Required() {
		stats["bond"] = map[string]interface{}{
			"required": true,
			"min_sats": s.bondChecker.MinSats(),
		}
	}

	if s.gossipMgr != nil {
		warnings := s.gossipMgr.SlashWarnings()
		if len(warnings) > 0 {
			stats["slash_warnings"] = warnings
		}
	}

	if spvInfo, spvWarnings := s.buildSPVStatus(); len(spvInfo) > 0 {
		stats["spv"] = spvInfo
		warnings = append(warnings, spvWarnings...)
	}

	if s.gatewayStatsFn != nil {
		if g := s.gatewayStatsFn(); len(g) > 0 {
			stats["gateway"] = g
		}
	}
	for key, value := range s.certificateStats() {
		stats[key] = value
	}
	if t := s.trackingStats(); t != nil {
		stats["tracking"] = t
	}
	if cs := s.contentServer.ServeStatus(); cs != nil { // [content] serve, when not "all"
		stats["content"] = cs
	}

	if s.isAuthed(r) { // the operator's view only (brc121.go)
		stats["brc121"] = s.paymentGate.brc121Status()
	}
	if len(warnings) > 0 {
		stats["warnings"] = warnings
	}

	writeJSON(w, http.StatusOK, stats)
}

func (s *Server) handleHeadersTip(w http.ResponseWriter, r *http.Request) {
	tip := s.headerStore.Tip()
	hash, err := s.headerStore.HashAtHeight(tip)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to get tip hash")
		return
	}
	resp := map[string]interface{}{
		"height": tip,
		"hash":   hash.String(),
		// chainwork lets a client compare cumulative PoW across sources in ONE
		// call (the strongest cross-source / most-work-chain signal) instead of
		// re-summing headers. Decimal string — it exceeds uint64 at chain scale.
		"chainwork": s.headerStore.Work().String(),
	}
	// time is the tip block's header timestamp (unix seconds) so a client can
	// gauge this node's freshness/staleness without a second call.
	if raw, err := s.headerStore.HeaderAtHeight(tip); err == nil {
		var hdr wire.BlockHeader
		if err := hdr.Deserialize(bytes.NewReader(raw)); err == nil {
			resp["time"] = hdr.Timestamp.Unix()
		}
	}
	writeJSON(w, http.StatusOK, resp)
}

// handleHeadersRange returns N consecutive raw 80-byte block headers as JSON
// (default) or concatenated bytes (Accept: application/octet-stream). Used by
// SPV-proof builders that need raw headers to verify a Merkle path on-chain.
func (s *Server) handleHeadersRange(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	fromStr := q.Get("from")
	countStr := q.Get("count")
	if fromStr == "" || countStr == "" {
		writeError(w, http.StatusBadRequest, "from and count are required")
		return
	}
	from, err := strconv.ParseUint(fromStr, 10, 32)
	if err != nil {
		writeError(w, http.StatusBadRequest, "from must be a non-negative integer")
		return
	}
	count, err := strconv.ParseUint(countStr, 10, 32)
	if err != nil {
		writeError(w, http.StatusBadRequest, "count must be a positive integer")
		return
	}
	if count < 1 {
		writeError(w, http.StatusBadRequest, "count must be >= 1")
		return
	}
	if count > MaxHeadersRange {
		writeError(w, http.StatusBadRequest, fmt.Sprintf("count must be <= %d", MaxHeadersRange))
		return
	}

	hdrs, tip, err := s.headerStore.RangeHeaders(uint32(from), uint32(count))
	if errors.Is(err, headers.ErrRangeExceedsTip) {
		writeJSON(w, http.StatusBadRequest, map[string]interface{}{
			"error":     "range exceeds local tip",
			"tipHeight": tip,
			"from":      from,
			"count":     count,
		})
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "header read failed: "+err.Error())
		return
	}

	if strings.Contains(r.Header.Get("Accept"), "application/octet-stream") {
		w.Header().Set("Content-Type", "application/octet-stream")
		w.WriteHeader(http.StatusOK)
		for _, h := range hdrs {
			_, _ = w.Write(h)
		}
		return
	}

	hexHeaders := make([]string, len(hdrs))
	for i, h := range hdrs {
		hexHeaders[i] = hex.EncodeToString(h)
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{
		"from":      from,
		"count":     count,
		"tipHeight": tip,
		"headers":   hexHeaders,
	})
}

// handleTxStatus reports a transaction's confirmation status: its canonical
// txStatus and how many confirmations it has, counted against the node's LOCAL
// PoW-validated header tip. It is a convenience/UX signal so SPV consumers can
// offload confirmation polling from external explorers onto any Anvil node — for
// a TRUSTLESS mined proof, use GET /tx/{txid}/beef and verify it. Mounted
// openPublic (free, never token/payment-gated) so the poll is portable across
// operators.
//
// Response fields (canonical — matching ARC GET /v1/tx and go-sdk ChainTracker):
//   - txid          the queried txid
//   - txStatus      ARC status, passed through when ARC-sourced (MINED,
//     SEEN_ON_NETWORK, DOUBLE_SPEND_ATTEMPTED, …); synthesized
//     MINED/SEEN_ON_NETWORK on the WoC fallback
//   - confirmations currentHeight − blockHeight + 1 (0 when unmined); >=1 == mined
//   - blockHeight   present only when mined
//   - currentHeight the node's local PoW header tip (ChainTracker.CurrentHeight)
//   - source        "arc" | "woc" — which upstream answered (txStatus fidelity)
//
// Responses: 200 (found), 404 (not found), 400 (bad txid), 502 (upstream down).
// A tx mined in a block the node's headers have not yet reached (blockHeight >
// currentHeight, under sync lag) yields confirmations 0 with blockHeight >
// currentHeight, making that state unambiguous.
func (s *Server) handleTxStatus(w http.ResponseWriter, r *http.Request) {
	txid := r.PathValue("txid")
	// Reject a non-hex (or wrong-length) txid LOCALLY so garbage input can never
	// be proxied to ARC/WoC — 32 bytes == 64 hex chars.
	if raw, err := hex.DecodeString(txid); err != nil || len(raw) != 32 {
		writeError(w, http.StatusBadRequest, "txid must be 64 hex characters")
		return
	}
	if s.proofFetcher == nil {
		writeError(w, http.StatusServiceUnavailable, "tx status unavailable: no proof fetcher configured")
		return
	}

	var status *spv.TxStatusResult
	var err error
	if contextual, ok := s.proofFetcher.(contextualTxStatusFetcher); ok {
		status, err = contextual.TxStatusContext(r.Context(), txid)
	} else {
		status, err = s.proofFetcher.TxStatus(txid)
	}
	if err != nil {
		s.logger.Debug("tx status lookup failed", "txid", txid, "error", err)
		writeError(w, http.StatusBadGateway, "tx status lookup unavailable")
		return
	}
	if !status.Found {
		writeError(w, http.StatusNotFound, "transaction not found")
		return
	}

	tip := s.headerStore.Tip()
	resp := map[string]interface{}{
		"txid":          txid,
		"txStatus":      status.Status,
		"currentHeight": tip,
		"source":        status.Source,
	}
	if status.Mined {
		resp["blockHeight"] = status.BlockHeight
		confirmations := 0
		if tip >= status.BlockHeight {
			confirmations = int(tip - status.BlockHeight + 1)
		}
		resp["confirmations"] = confirmations
	} else {
		resp["confirmations"] = 0
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) buildHeaderStatus() (map[string]interface{}, []string) {
	tip := s.headerStore.Tip()
	work := s.headerStore.Work()
	info := map[string]interface{}{
		"height": tip,
		"work":   work.String(),
	}
	var warnings []string

	if hash, err := s.headerStore.HashAtHeight(tip); err == nil && hash != nil {
		info["hash"] = hash.String()
	}
	if raw, err := s.headerStore.HeaderAtHeight(tip); err == nil {
		var header wire.BlockHeader
		if err := header.Deserialize(bytes.NewReader(raw)); err == nil {
			tipTime := header.Timestamp.UTC()
			lag := int(time.Since(header.Timestamp).Seconds())
			if lag < 0 {
				lag = 0
			}
			info["tip_time"] = tipTime.Format(time.RFC3339)
			info["sync_lag_secs"] = lag
			if lag > 1800 {
				warnings = append(warnings, fmt.Sprintf("headers are stale (sync lag %ds)", lag))
			}
		}
	}
	if s.headerSyncStatus != nil {
		sync := s.headerSyncStatus()
		info["sync"] = sync
		if sync.LastError != "" {
			warnings = append(warnings, "latest header sync failed: "+sync.LastError)
		}
	}
	// Observe-only: headers whose bits differ from the exact difficulty
	// algorithm are counted here and kept, so this never adds a warning.
	if dc, ok := s.headerStore.(interface {
		DifficultyCheck() headers.DifficultyCheckStats
	}); ok {
		info["difficulty_check"] = dc.DifficultyCheck()
	}
	warnings = append(warnings, s.headerIntegrity(info)...) // handlers_status_headers.go
	return info, warnings
}

func (s *Server) buildSPVStatus() (map[string]interface{}, []string) {
	info := map[string]interface{}{}
	var warnings []string

	if s.spvProofSource != "" {
		info["proof_source"] = s.spvProofSource
	}
	if s.proofStore != nil {
		info["proofs_stored"] = s.proofStore.Count()
	}
	if s.validator != nil {
		stats := s.validator.Stats()
		info["validations"] = stats
		if stats.Invalid > 0 {
			warnings = append(warnings, fmt.Sprintf("SPV validation failures observed (%d invalid)", stats.Invalid))
		}
	}

	if len(info) == 0 {
		return nil, warnings
	}
	return info, warnings
}
