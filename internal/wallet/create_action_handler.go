package wallet

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"

	"github.com/BSVanon/Anvil/internal/nodeaction"
	"github.com/bsv-blockchain/go-sdk/chainhash"
	sdk "github.com/bsv-blockchain/go-sdk/wallet"
)

// handleCreateAction is POST /wallet/create-action. The node's own label is
// reserved: an operator action that carried it would be found and aborted by
// the node's runtime abort (AbortNodeUnsignedActions), so it is refused.
func (nw *NodeWallet) handleCreateAction(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "failed to read body"})
		return
	}

	var args sdk.CreateActionArgs
	if err := json.Unmarshal(body, &args); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": fmt.Sprintf("invalid JSON: %v", err)})
		return
	}
	for _, label := range args.Labels {
		if label == nodeaction.Label {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "the label " + nodeaction.Label + " is reserved for the node's own actions"})
			return
		}
	}

	if args.Options != nil {
		err := nw.checkAdvertSendWith(r.Context(), sendWithIDs(args.Options.SendWith))
		if writeAdvertCreateGuardError(w, err) {
			return
		}
	}
	result, err := nw.inner.CreateAction(r.Context(), args, "anvil")
	if err != nil {
		if writeAdvertCreateGuardError(w, err) {
			return
		}
		writeActionError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, result)
}

func (nw *NodeWallet) refuseHeldSendWith(ctx context.Context, w http.ResponseWriter, ids []chainhash.Hash) bool {
	return writeAdvertGuardError(w, nw.checkAdvertSendWith(ctx, sendWithIDs(ids)))
}

func sendWithIDs(ids []chainhash.Hash) []string {
	txids := make([]string, len(ids))
	for i, id := range ids {
		txids[i] = id.String()
	}
	return txids
}

func writeAdvertCreateGuardError(w http.ResponseWriter, err error) bool {
	if errors.Is(err, errAdvertPostHeld) {
		err = errAdvertOutputHeld
	}
	return writeAdvertGuardError(w, err)
}
