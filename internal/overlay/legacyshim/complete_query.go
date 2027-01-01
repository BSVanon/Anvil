package legacyshim

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"

	"github.com/BSVanon/Anvil/internal/counters"
	"github.com/BSVanon/Anvil/internal/overlay/gaspstatus"
	"github.com/BSVanon/Anvil/internal/overlay/lookupguard"
	"github.com/BSVanon/Anvil/internal/overlay/overlayctx"
	"github.com/BSVanon/Anvil/internal/overlay/routeguard"
	"github.com/BSVanon/Anvil/internal/overlay/v3engine"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-sdk/overlay/lookup"
	"github.com/bsv-blockchain/go-sdk/transaction"
)

func writeCompleteRefusal(w http.ResponseWriter, refusal v3engine.CompleteRefusal) {
	if refusal.Code == "" {
		writeLegacyError(w, refusal.Status, refusal.Text)
		return
	}
	writeJSON(w, refusal.Status, map[string]string{"error": refusal.Text, "code": refusal.Code})
}

func (s *Shim) writeCompleteLookup(w http.ResponseWriter, r *http.Request, t *routeguard.Ticket, eng *engine.Engine, service, topicSync string, selection *lookupguard.Selection) {
	ctx := overlayctx.ReadOnly(r.Context())
	page := lookupguard.NewJSONPage(selection.Limit())
	parser := s.Parsers[service]
	encodingOK := true
	var encodeErr error
	var points []transaction.Outpoint
	err := selection.Hydrate(ctx, eng, func(item *lookup.OutputListItem, op *transaction.Outpoint) bool {
		if selection.Limit() == routeguard.LookupAllowance && !lookupguard.FitsLegacyJSON(item) {
			return true
		}
		output, err := s.reconstructLegacyOutput(ctx, service, parser, item, &encodingOK)
		if err != nil {
			return true
		}
		if !page.FitsAlone(base64.StdEncoding.EncodedLen(len(output.OutputScript))) {
			return true
		}
		var encoded []byte
		encoded, encodeErr = json.Marshal(output)
		return encodeErr == nil && page.TakeOutput(encoded, op, selection.Terminal, &points)
	})
	if errors.Is(err, lookupguard.ErrIncomplete) {
		writeCompleteRefusal(w, v3engine.CompleteLookupRefusal(err, true))
		return
	}
	if err != nil || encodeErr != nil {
		writeLegacyError(w, http.StatusInternalServerError, "lookup failed")
		return
	}
	keep, err := selection.Terminal.Mask(ctx, points)
	if err != nil {
		writeQueryError(w, r, err, true)
		return
	}
	page.Outputs = lookupguard.KeepPage(page.Outputs, keep)
	encoded, err := json.Marshal(page)
	if err != nil {
		writeLegacyError(w, http.StatusInternalServerError, "lookup failed")
		return
	}
	if topicSync != "" {
		w.Header().Set(gaspstatus.TopicSyncDoneHeader, topicSync)
	}
	selection.WriteCompleteHeaders(w, len(page.Outputs), encodingOK)
	t.Close()
	boundAnswerWrite(w, len(encoded))
	counters.Lookups.Inc()
	writeJSONBytes(w, http.StatusOK, encoded)
}
