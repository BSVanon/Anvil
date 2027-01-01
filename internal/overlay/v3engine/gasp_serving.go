package v3engine

import (
	"context"
	"errors"
	"math"
	"net/http"
	"slices"

	"github.com/BSVanon/Anvil/internal/overlay/routeguard"
	"github.com/BSVanon/Anvil/internal/overlay/storage"
	"github.com/BSVanon/Anvil/internal/overlay/topics"
	"github.com/BSVanon/Anvil/internal/sidecar"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/gasp"
	"github.com/bsv-blockchain/go-sdk/transaction"
)

type topicOutputFilter interface {
	OpenTopicOutputFilter(context.Context, string) (storage.TopicOutputCheck, func(), error)
}

// renderGASPAnswer keeps the terminal check with rendering when the member
// transport buffers the reply before signing. The outer ticket covers the
// signed response; the handler's ticket stays live through rendering.
func renderGASPAnswer(ctx context.Context, w http.ResponseWriter, topic string, ticket *routeguard.Ticket, render func()) bool {
	for topic == identityGASPTopic && w != nil {
		if buffered, ok := w.(interface{ BeforeSigning(func()) }); ok {
			// A handler error can discard the render. The request then owns
			// cleanup of the ticket until its context is canceled.
			stop := context.AfterFunc(ctx, ticket.Close)
			buffered.BeforeSigning(func() {
				stop()
				defer ticket.Close()
				render()
			})
			return true
		}
		wrapped, ok := w.(interface{ Unwrap() http.ResponseWriter })
		if !ok {
			break
		}
		w = wrapped.Unwrap()
	}
	render()
	return false
}

func (s detachedStorage) OpenTopicOutputFilter(ctx context.Context, topic string) (storage.TopicOutputCheck, func(), error) {
	return openGASPOutputFilter(reading(ctx), s.inner, topic)
}

func openGASPOutputFilter(ctx context.Context, store engine.Storage, topic string) (storage.TopicOutputCheck, func(), error) {
	if filter, ok := store.(topicOutputFilter); ok {
		return filter.OpenTopicOutputFilter(ctx, topic)
	}
	// An engine without a bound evidence reader cannot serve identity.
	return nil, func() {}, nil
}

// keepGASPOutputs rechecks the completed page in one snapshot. The caller
// preserves its cursor from selection, including when the last row is dropped.
func keepGASPOutputs[T any](ctx context.Context, store engine.Storage, topic string, outputs []T, point func(T) *transaction.Outpoint) ([]T, error) {
	if topic != topics.IdentityTopicName || len(outputs) == 0 {
		return outputs, nil
	}
	check, release, err := openGASPOutputFilter(ctx, store, topic)
	defer release()
	if err != nil || check == nil {
		return nil, err
	}
	kept := outputs[:0]
	for _, output := range outputs {
		visible, err := check(point(output))
		if err != nil {
			return nil, err
		}
		if visible {
			kept = append(kept, output)
		}
	}
	return kept, nil
}

type publicGASPPage struct {
	*gasp.InitialResponse
	After *transaction.Outpoint `json:"after,omitempty"`
}

const maxGASPPageReselections = 3

func (h *Handlers) publicGASPPage(ctx context.Context, request memberSyncRequest, topic string) (publicGASPPage, error) {
	query := gasp.InitialRequest{Version: request.Version, Since: request.Since, Limit: request.Limit}
	identity := topic == topics.IdentityTopicName
	if identity {
		ctx = storage.WithScoreAfter(ctx, request.After)
		query.Limit++ // One lookahead lets a score-only cursor advance safely.
	}
	for attempt := 0; attempt <= maxGASPPageReselections; attempt++ {
		resp, err := h.Engine.ProvideForeignSyncResponse(ctx, &query, topic)
		if err != nil {
			return publicGASPPage{}, err
		}
		if resp == nil {
			resp = &gasp.InitialResponse{Since: request.Since}
		}
		page := publicGASPPage{InitialResponse: resp}
		if resp.UTXOList == nil {
			resp.UTXOList = []*gasp.Output{}
		}
		if !identity || len(resp.UTXOList) == 0 {
			return page, nil
		}
		tied := false
		if len(resp.UTXOList) > int(request.Limit) {
			tied = resp.UTXOList[request.Limit].Score == resp.UTXOList[request.Limit-1].Score
			resp.UTXOList = resp.UTXOList[:request.Limit]
		}
		selectedCount := len(resp.UTXOList)
		last := resp.UTXOList[selectedCount-1]
		resp.UTXOList, err = keepGASPOutputs(ctx, h.Engine.Storage, topic, resp.UTXOList, (*gasp.Output).Outpoint)
		if err != nil {
			return publicGASPPage{}, err
		}
		if len(resp.UTXOList) < selectedCount && !slices.ContainsFunc(resp.UTXOList, func(output *gasp.Output) bool {
			// The score index sorts ties by displayed txid and decimal vout.
			return output.Score > request.Since || (request.After != nil &&
				output.Score == request.Since && output.Outpoint().String() > request.After.String())
		}) {
			// The client can stop when a shortened page cannot advance its
			// cursor. Select again from the original cursor.
			continue
		}
		resp.Since = last.Score
		if tied {
			page.After = last.Outpoint()
		} else {
			resp.Since = math.Nextafter(last.Score, math.Inf(1))
		}
		return page, nil
	}
	return publicGASPPage{}, sidecar.ErrLookupUnavailable
}

func checkGASPIdentityRoot(ctx context.Context, store engine.Storage, root *transaction.Outpoint) error {
	check, release, err := openGASPOutputFilter(ctx, store, topics.IdentityTopicName)
	defer release()
	if err != nil {
		return err
	}
	return requireGASPOutput(check, root)
}

func requireGASPOutput(check storage.TopicOutputCheck, op *transaction.Outpoint) error {
	if check != nil {
		visible, err := check(op)
		if err != nil || visible {
			return err
		}
	}
	return engine.ErrNotFound
}

// checkGASPIdentityNode rechecks the graph root and any topic output named by
// the response in one snapshot. Ordinary BEEF dependencies need no topic row.
func checkGASPIdentityNode(ctx context.Context, store engine.Storage, root, target *transaction.Outpoint, node *gasp.Node) error {
	checkTarget := false
	if *root != *target {
		topic := topics.IdentityTopicName
		row, err := store.FindOutput(ctx, target, &topic, nil, false)
		if err != nil && !errors.Is(err, engine.ErrNotFound) {
			return err
		}
		checkTarget = row != nil
		if !checkTarget {
			tx, err := transaction.NewTransactionFromHex(node.RawTx)
			if err != nil {
				return err
			}
			if uint64(target.Index) >= uint64(len(tx.Outputs)) {
				return engine.ErrNotFound
			}
			_, err = topics.ParseIdentityLockingScript(*tx.Outputs[target.Index].LockingScript)
			checkTarget = err == nil
		}
	}
	check, release, err := openGASPOutputFilter(ctx, store, topics.IdentityTopicName)
	defer release()
	if err != nil {
		return err
	}
	if err := requireGASPOutput(check, root); err != nil {
		return err
	}
	if checkTarget {
		return requireGASPOutput(check, target)
	}
	return nil
}

const identityGASPTopic = topics.IdentityTopicName
