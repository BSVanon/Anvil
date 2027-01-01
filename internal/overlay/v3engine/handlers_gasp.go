package v3engine

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"time"

	"github.com/BSVanon/Anvil/internal/overlay/provenance"
	"github.com/BSVanon/Anvil/internal/overlay/routeguard"
	"github.com/BSVanon/Anvil/internal/sidecar"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/gasp"
	"github.com/bsv-blockchain/go-sdk/transaction"
)

const (
	maxGASPSyncOutputs       uint32 = 1000
	maxGASPSyncResponseBytes        = 1 << 20
)

// GASP federation HTTP routes.
//
// Wire format is the canonical BRC-88 / overlay-services contract:
//
//   POST /requestSyncResponse
//     X-BSV-Topic: <topic>
//     Body: gasp.InitialRequest JSON  ({version, since, limit?})
//     200:  gasp.InitialResponse JSON ({UTXOList:[{txid,outputIndex,score}], since})
//
//   POST /requestForeignGASPNode
//     X-BSV-Topic: <topic>
//     Body: gasp.NodeRequest JSON     ({graphID, txid, outputIndex, metadata})
//     200:  gasp.Node JSON
//
// Both routes use the canonical gasp.* types from the pinned overlay SDK.
// Identity sync also accepts Anvil's member-style after cursor when a
// score tie spans pages.

// RequestSyncResponse handles POST /requestSyncResponse. A federation
// peer asks us for our state of a topic so it can run its half of a
// GASP sync. We respond with the list of currently-known UTXOs on that
// topic plus a "since" timestamp the peer can use to incrementally sync
// next time.
//
// Topic is delivered via X-BSV-Topic header per canonical OpenAPI spec.
// Returns 400 on malformed body, 400 on missing topic, 500 on engine
// errors.
func (h *Handlers) RequestSyncResponse(w http.ResponseWriter, r *http.Request) {
	h.requestSyncResponse(w, r, provenance.RequesterPublic)
}

// MemberRequestSyncResponse serves the canonical GASP response body to a
// caller whose BRC-31 identity has already passed the API server's member gate.
func (h *Handlers) MemberRequestSyncResponse(w http.ResponseWriter, r *http.Request) {
	h.memberRequestSyncResponse(w, r)
}

func (h *Handlers) requestSyncResponse(w http.ResponseWriter, r *http.Request, requester provenance.Requester) {
	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, "POST required")
		return
	}
	topic := r.Header.Get("X-BSV-Topic")
	if topic == "" {
		writeError(w, http.StatusBadRequest, "X-BSV-Topic header required")
		return
	}
	t, body, ok := h.readJSON(w, r, routeguard.GASPRoute)
	if !ok {
		return
	}
	defer t.Close()
	var initial gasp.InitialRequest
	if err := json.Unmarshal(body, &initial); err != nil {
		writePublicError(w, http.StatusBadRequest, "invalid JSON", err)
		return
	}
	req := memberSyncRequest{Version: initial.Version, Since: initial.Since, Limit: initial.Limit}
	if topic == identityGASPTopic {
		if err := json.Unmarshal(body, &req); err != nil {
			writePublicError(w, http.StatusBadRequest, "invalid JSON", err)
			return
		}
	}
	if req.Limit == 0 || req.Limit > maxGASPSyncOutputs {
		req.Limit = maxGASPSyncOutputs
	}
	deadline := time.Now().Add(routeguard.JSONReadTimeout)
	requesterCtx := provenance.WithRequester(readOnly(r), requester)
	ctx, cancel := context.WithDeadline(requesterCtx, deadline)
	defer cancel()
	resp, err := h.publicGASPPage(ctx, req, topic)
	if errors.Is(err, sidecar.ErrLookupUnavailable) {
		writeLookupError(w, err)
		return
	}
	if err != nil {
		writePublicError(w, http.StatusInternalServerError, "sync response failed", err)
		return
	}
	encoded, err := json.Marshal(resp)
	if err != nil {
		writePublicError(w, http.StatusInternalServerError, "encode sync response failed", err)
		return
	}
	if len(encoded) > maxGASPSyncResponseBytes {
		writeError(w, http.StatusInternalServerError, "sync response exceeds server limit")
		return
	}
	_ = http.NewResponseController(w).SetWriteDeadline(deadline)
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(encoded)
}

// RequestForeignGASPNode handles POST /requestForeignGASPNode. A
// federation peer asks us for a specific GASP graph node — the raw
// transaction plus optional proof and metadata — so it can backfill a
// UTXO it learned about via /requestSyncResponse. Returns the node if
// we have it; 404 if we don't.
//
// Topic via X-BSV-Topic header. Request body is gasp.NodeRequest.
// Returns 400 on malformed body, 400 on missing topic, 404 on missing
// output (engine.ErrMissingOutput | engine.ErrNotFound), 500 on other
// engine errors.
func (h *Handlers) RequestForeignGASPNode(w http.ResponseWriter, r *http.Request) {
	h.requestForeignGASPNode(w, r, provenance.RequesterPublic)
}

// MemberRequestForeignGASPNode serves a canonical GASP node to a caller whose
// BRC-31 identity has already passed the API server's member gate.
func (h *Handlers) MemberRequestForeignGASPNode(w http.ResponseWriter, r *http.Request) {
	h.requestForeignGASPNode(w, r, provenance.RequesterMember)
}

func (h *Handlers) requestForeignGASPNode(w http.ResponseWriter, r *http.Request, requester provenance.Requester) {
	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, "POST required")
		return
	}
	topic := r.Header.Get("X-BSV-Topic")
	if topic == "" {
		writeError(w, http.StatusBadRequest, "X-BSV-Topic header required")
		return
	}
	t, body, ok := h.readJSON(w, r, routeguard.GASPRoute)
	if !ok {
		return
	}
	deferred := false
	defer func() {
		if !deferred {
			t.Close()
		}
	}()
	var req gasp.NodeRequest
	if err := json.Unmarshal(body, &req); err != nil {
		writePublicError(w, http.StatusBadRequest, "invalid JSON", err)
		return
	}
	if req.GraphID == nil {
		writeError(w, http.StatusBadRequest, "graphID required")
		return
	}
	if req.Txid == nil {
		writeError(w, http.StatusBadRequest, "txid required")
		return
	}
	outpoint := &transaction.Outpoint{Txid: *req.Txid, Index: req.OutputIndex}
	requesterCtx := provenance.WithRequester(readOnly(r), requester)
	if topic == identityGASPTopic {
		if err := checkGASPIdentityRoot(requesterCtx, h.Engine.Storage, req.GraphID); err != nil {
			writeGASPNodeError(w, err)
			return
		}
	}
	memberReservation := int64(0)
	if requester == provenance.RequesterPublic && gaspNodePermanentlyUnavailable(r.Context(), h.Engine.Storage, req.Txid) {
		writeError(w, GASPNodePermanentlyUnavailableStatus, "node permanently unavailable")
		return
	}
	if requester == provenance.RequesterMember {
		var reserved bool
		memberReservation, reserved = h.reserveSignedMemberGASPNode(w, r, h.Engine.Storage, req.Txid)
		if !reserved {
			return
		}
	}
	if requester == provenance.RequesterPublic && !h.reservePublicGASPNode(w, r, t, h.Engine.Storage, req.Txid) {
		return
	}
	node, err := h.Engine.ProvideForeignGASPNode(requesterCtx, req.GraphID, outpoint, topic)
	if err != nil {
		writeGASPNodeError(w, err)
		return
	}
	if node == nil {
		writeError(w, http.StatusNotFound, "node not found")
		return
	}
	deferred = renderGASPAnswer(r.Context(), w, topic, t, func() {
		if topic == identityGASPTopic {
			if err := checkGASPIdentityNode(requesterCtx, h.Engine.Storage, req.GraphID, outpoint, node); err != nil {
				writeGASPNodeError(w, err)
				return
			}
		}
		if requester == provenance.RequesterMember && writeSignedMemberGASPNode(w, r, node, memberReservation) {
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(node)
	})
}

func writeGASPNodeError(w http.ResponseWriter, err error) {
	if errors.Is(err, engine.ErrMissingOutput) || errors.Is(err, engine.ErrNotFound) {
		writeError(w, http.StatusNotFound, "node not found")
		return
	}
	writePublicError(w, http.StatusInternalServerError, "node lookup failed", err)
}
