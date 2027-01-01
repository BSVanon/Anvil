package v3engine

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"

	"github.com/BSVanon/Anvil/internal/counters"
	declaredlookup "github.com/BSVanon/Anvil/internal/overlay/declared/lookup"
	"github.com/BSVanon/Anvil/internal/overlay/gaspstatus"
	"github.com/BSVanon/Anvil/internal/overlay/lookupguard"
	"github.com/BSVanon/Anvil/internal/overlay/routeguard"
	"github.com/BSVanon/Anvil/internal/publicerr"
	"github.com/BSVanon/Anvil/internal/sidecar"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-sdk/overlay/lookup"
	"github.com/bsv-blockchain/go-sdk/transaction"
)

type CompleteRefusal struct {
	Status int
	Code   string
	Text   string
}

func BadComplete() CompleteRefusal {
	return CompleteRefusal{http.StatusBadRequest, "bad_complete", "invalid complete lookup request"}
}

// PublicLookupRefusal maps a service's fixed error into the lookup envelope.
func PublicLookupRefusal(err error) (CompleteRefusal, bool) {
	var coded publicerr.CodedError
	if errors.As(err, &coded) {
		return CompleteRefusal{coded.HTTPStatus(), coded.PublicCode(), coded.PublicMessage()}, true
	}
	return CompleteRefusal{}, false
}

func CompleteLookupRefusal(err error, enumerating bool) CompleteRefusal {
	if refusal, ok := PublicLookupRefusal(err); ok {
		return refusal
	}
	var queryErr *declaredlookup.Error
	switch {
	case errors.As(err, &queryErr) && queryErr.Code == declaredlookup.CodePagingConflict:
		return CompleteRefusal{http.StatusBadRequest, string(declaredlookup.CodePagingConflict), declaredlookup.PagingConflictText}
	case errors.As(err, &queryErr) && queryErr.Code == declaredlookup.CodeQueryTooBroad:
		return CompleteRefusal{http.StatusServiceUnavailable, "candidates_over_limit", "query exceeds the candidate limit"}
	case queryErr != nil && queryErr.Code == declaredlookup.CodeInvalidQuery:
		return CompleteRefusal{Status: http.StatusBadRequest, Text: "lookup failed"}
	case errors.Is(err, engine.ErrUnknownTopic):
		return CompleteRefusal{Status: http.StatusBadRequest, Text: "unknown lookup service"}
	case errors.Is(err, routeguard.ErrBusy), errors.Is(err, sidecar.ErrLookupUnavailable):
		return CompleteRefusal{Status: http.StatusServiceUnavailable, Text: "lookup service temporarily unavailable"}
	case enumerating:
		return CompleteRefusal{http.StatusServiceUnavailable, "lookup_incomplete", "lookup could not enumerate all matches"}
	default:
		return CompleteRefusal{Status: http.StatusBadRequest, Text: "lookup failed"}
	}
}

func writeCompleteRefusal(w http.ResponseWriter, refusal CompleteRefusal) {
	writeJSON(w, refusal.Status, errorEnvelope{Status: "error", Code: refusal.Code, Message: refusal.Text})
}

func (h *Handlers) lookupComplete(w http.ResponseWriter, r *http.Request, t *routeguard.Ticket, question *lookup.LookupQuestion) {
	topicSync := h.TopicSync.HeaderValue(question.Service)
	ctx := lookupguard.WithFixedDiagnostics(readOnly(r.WithContext(t.LookupContext(r.Context()))))
	selection, err := lookupguard.SelectComplete(ctx, h.Engine, question)
	if err != nil {
		setLookupRetryAfter(w, err)
		writeCompleteRefusal(w, CompleteLookupRefusal(err, true))
		return
	}
	binary := r.Header.Get("x-aggregation") == "yes"
	var prepared preparedLookup
	if selection == nil {
		result, err := lookupguard.LookupForWire(ctx, h.Engine, question, 0, binary)
		if err != nil {
			setLookupRetryAfter(w, err)
			writeCompleteRefusal(w, CompleteLookupRefusal(err, false))
			return
		}
		if binary {
			result, err = capAggregate(result, 0, true)
			if err != nil {
				writeError(w, http.StatusInternalServerError, "encode answer failed")
				return
			}
		}
		if err := result.CheckPage(ctx); err != nil {
			setLookupRetryAfter(w, err)
			writeCompleteRefusal(w, CompleteLookupRefusal(err, false))
			return
		}
		prepared, err = prepareUnwired(result.Answer, binary)
		if err != nil {
			writeError(w, http.StatusInternalServerError, "encode answer failed")
			return
		}
		lookupguard.WriteHeaders(w, result)
	} else {
		if binary {
			prepared, err = prepareCompleteAggregate(ctx, h.Engine, selection)
		} else {
			prepared, err = prepareCompleteJSON(ctx, h.Engine, selection)
		}
		if err != nil {
			if errors.Is(err, lookupguard.ErrIncomplete) || errors.Is(err, sidecar.ErrLookupUnavailable) {
				setLookupRetryAfter(w, err)
				writeCompleteRefusal(w, CompleteLookupRefusal(err, true))
			} else {
				writeError(w, http.StatusInternalServerError, "encode answer failed")
			}
			return
		}
	}
	if topicSync != "" {
		w.Header().Set(gaspstatus.TopicSyncDoneHeader, topicSync)
	}
	selection.WriteCompleteHeaders(w, prepared.written, prepared.encodingOK)
	t.Close()
	boundAnswerWrite(w, len(prepared.body))
	counters.Lookups.Inc()
	w.Header().Set("Content-Type", prepared.mediaType)
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(prepared.body)
}

type preparedLookup struct {
	body       []byte
	mediaType  string
	written    int
	encodingOK bool
}

func prepareUnwired(answer *lookup.LookupAnswer, binary bool) (preparedLookup, error) {
	if binary {
		return prepareAggregate(answer, routeguard.LookupAllowance)
	}
	body, err := lookupguard.MarshalAnswer(answer)
	return preparedLookup{body: body, mediaType: "application/json"}, err
}

func prepareCompleteJSON(ctx context.Context, eng *engine.Engine, selection *lookupguard.Selection) (preparedLookup, error) {
	page := lookupguard.NewJSONPage(selection.Limit())
	var encodeErr error
	var points []transaction.Outpoint
	err := selection.Hydrate(ctx, eng, func(item *lookup.OutputListItem, op *transaction.Outpoint) bool {
		if !page.FitsAlone(base64.StdEncoding.EncodedLen(len(item.Beef))) {
			return true
		}
		var encoded []byte
		encoded, encodeErr = json.Marshal(item)
		return encodeErr == nil && page.TakeOutput(encoded, op, selection.Terminal, &points)
	})
	if err != nil {
		return preparedLookup{}, err
	}
	if encodeErr != nil {
		return preparedLookup{}, encodeErr
	}
	keep, err := selection.Terminal.Mask(ctx, points)
	if err != nil {
		return preparedLookup{}, err
	}
	page.Outputs = lookupguard.KeepPage(page.Outputs, keep)
	body, err := page.MarshalOutputList()
	return preparedLookup{body: body, mediaType: "application/json", written: len(page.Outputs), encodingOK: true}, err
}
