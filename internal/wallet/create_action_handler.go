package wallet

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"

	"github.com/BSVanon/Anvil/internal/nodeaction"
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

	result, err := nw.inner.CreateAction(r.Context(), args, "anvil")
	if err != nil {
		writeActionError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, result)
}
