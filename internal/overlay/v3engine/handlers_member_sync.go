package v3engine

import (
	"context"
	"encoding/json"
	"net/http"
	"time"

	"github.com/BSVanon/Anvil/internal/overlay/provenance"
	"github.com/BSVanon/Anvil/internal/overlay/routeguard"
	anvilstorage "github.com/BSVanon/Anvil/internal/overlay/storage"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/gasp"
	"github.com/bsv-blockchain/go-sdk/transaction"
)

type memberSyncStorage interface {
	FindMemberUTXOsForTopic(context.Context, string, float64, *transaction.Outpoint, uint32, bool) ([]*engine.Output, error)
}

// memberScanStorage is the bounded listing (storage.MaxMemberScanEntries): it
// also says where it stopped when the bound, not the limit, ended it.
type memberScanStorage interface {
	ScanMemberUTXOsForTopic(context.Context, string, float64, *transaction.Outpoint, uint32, bool) ([]*engine.Output, *anvilstorage.MemberScanResume, error)
}

type memberSyncRequest struct {
	Version int                   `json:"version"`
	Since   float64               `json:"since"`
	Limit   uint32                `json:"limit,omitempty"`
	After   *transaction.Outpoint `json:"after,omitempty"`
}

type memberSyncResponse struct {
	UTXOList []*gasp.Output        `json:"UTXOList"`
	Since    float64               `json:"since"`
	After    *transaction.Outpoint `json:"after,omitempty"`
	// Resume is present only when the scan bound ended the page: the position
	// of the last index entry walked, past the outputs returned, so a client
	// continues beyond a long run of spent entries. A client that does not know
	// the field ignores it.
	Resume *memberSyncResume `json:"resume,omitempty"`
}

type memberSyncResume struct {
	Since float64              `json:"since"`
	After transaction.Outpoint `json:"after"`
}

func (h *Handlers) memberRequestSyncResponse(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, "POST required")
		return
	}
	topic := r.Header.Get("X-BSV-Topic")
	if topic == "" {
		writeError(w, http.StatusBadRequest, "X-BSV-Topic header required")
		return
	}
	ticket, body, ok := h.readJSON(w, r, routeguard.GASPRoute)
	if !ok {
		return
	}
	deferred := false
	defer func() {
		if !deferred {
			ticket.Close()
		}
	}()
	var request memberSyncRequest
	if err := json.Unmarshal(body, &request); err != nil {
		writePublicError(w, http.StatusBadRequest, "invalid JSON", err)
		return
	}
	if request.Limit == 0 || request.Limit > maxGASPSyncOutputs {
		request.Limit = maxGASPSyncOutputs
	}
	store, ok := h.Engine.Storage.(memberSyncStorage)
	if !ok {
		writeError(w, http.StatusInternalServerError, "member sync cursor unavailable")
		return
	}
	deadline := time.Now().Add(routeguard.JSONReadTimeout)
	requesterCtx := provenance.WithRequester(readOnly(r), provenance.RequesterMember)
	ctx, cancel := context.WithDeadline(requesterCtx, deadline)
	defer cancel()
	var outputs []*engine.Output
	var resume *anvilstorage.MemberScanResume
	var err error
	if scanner, scans := h.Engine.Storage.(memberScanStorage); scans {
		outputs, resume, err = scanner.ScanMemberUTXOsForTopic(ctx, topic, request.Since, request.After, request.Limit, false)
	} else {
		outputs, err = store.FindMemberUTXOsForTopic(ctx, topic, request.Since, request.After, request.Limit, false)
	}
	if err != nil {
		writePublicError(w, http.StatusInternalServerError, "sync response failed", err)
		return
	}
	deferred = renderGASPAnswer(r.Context(), w, topic, ticket, func() {
		ctx, cancel := context.WithDeadline(requesterCtx, deadline)
		defer cancel()
		writeMemberGASPPage(ctx, w, h.Engine.Storage, topic, request.Since, outputs, resume, deadline)
	})
}

func writeMemberGASPPage(ctx context.Context, w http.ResponseWriter, store engine.Storage, topic string, since float64, outputs []*engine.Output, resume *anvilstorage.MemberScanResume, deadline time.Time) {
	response := memberSyncResponse{UTXOList: make([]*gasp.Output, 0, len(outputs)), Since: since}
	var selectedTail *engine.Output
	if len(outputs) > 0 {
		selectedTail = outputs[len(outputs)-1]
	}
	outputs, err := keepGASPOutputs(ctx, store, topic, outputs, func(output *engine.Output) *transaction.Outpoint {
		return &output.Outpoint
	})
	if err != nil {
		writePublicError(w, http.StatusInternalServerError, "sync response failed", err)
		return
	}
	if outputs == nil && selectedTail != nil {
		// A closed terminal filter has no eligible page or position.
		selectedTail, resume = nil, nil
	}
	for _, output := range outputs {
		response.UTXOList = append(response.UTXOList, &gasp.Output{
			Txid: output.Outpoint.Txid, OutputIndex: output.Outpoint.Index, Score: output.Score,
		})
	}
	var servedTail *engine.Output
	if len(outputs) > 0 {
		servedTail = outputs[len(outputs)-1]
		response.Since = servedTail.Score
		response.After = &servedTail.Outpoint
	}
	if resume == nil && selectedTail != servedTail {
		resume = &anvilstorage.MemberScanResume{Score: selectedTail.Score, After: selectedTail.Outpoint}
	}
	if resume != nil {
		response.Resume = &memberSyncResume{Since: resume.Score, After: resume.After}
	}
	encoded, err := json.Marshal(response)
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
