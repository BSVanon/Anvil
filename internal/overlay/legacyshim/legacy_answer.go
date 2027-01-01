package legacyshim

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/BSVanon/Anvil/internal/overlay/lookupguard"
	"github.com/BSVanon/Anvil/internal/overlay/routeguard"
	"github.com/bsv-blockchain/go-sdk/overlay/lookup"
	"github.com/bsv-blockchain/go-sdk/transaction"
)

// canonicalToLegacyAnswer reshapes a canonical LookupAnswer into the
// legacy form. For output-list answers it parses each BEEF, extracts
// the per-output script, and asks the service-specific ScriptParser to
// recover the Metadata blob legacy callers expect.
//
// Errors during per-output reconstruction are *logged as missing
// metadata* (we just omit the field) rather than failing the whole
// query, because failing would be a worse UX than returning the
// outpoint without its rich metadata. Callers can detect the missing-
// metadata case by the absent JSON field.
func (s *Shim) canonicalToLegacyAnswer(
	ctx context.Context,
	service string,
	result lookupguard.Result,
) (*legacyLookupAnswer, error) {
	answer := result.Answer
	if answer == nil {
		return &legacyLookupAnswer{Type: "output-list"}, nil
	}

	switch answer.Type {
	case lookup.AnswerTypeFreeform:
		return &legacyLookupAnswer{
			Type:   "freeform",
			Result: answer.Result,
		}, nil

	case lookup.AnswerTypeOutputList, lookup.AnswerTypeFormula:
		out := &legacyLookupAnswer{Type: "output-list"}
		parser := s.Parsers[service]
		out.Outputs = make([]legacyAdmittedOutput, 0, len(answer.Outputs))
		for i, item := range answer.Outputs {
			if item == nil || len(item.Beef) == 0 {
				continue
			}
			legacy, err := s.reconstructLegacyOutput(ctx, service, parser, item, nil)
			if err != nil {
				// Skip this output but don't fail the whole answer.
				continue
			}
			out.Outputs = append(out.Outputs, legacy)
			if len(result.Positions) != 0 {
				out.positions = append(out.positions, result.Positions[i])
			}
		}
		return out, nil

	default:
		return nil, fmt.Errorf("legacyshim: unsupported answer type %q", answer.Type)
	}
}

type boundLegacyPage struct {
	points  []transaction.Outpoint
	Type    string            `json:"type"`
	Outputs []json.RawMessage `json:"outputs,omitempty"`
}

// convertBoundLegacyPage retains only the encoded outputs that fit the page.
// Reconstructing the next selection accounts for metadata before we keep it.
func (s *Shim) convertBoundLegacyPage(ctx context.Context, service string, result *lookupguard.Result) (boundLegacyPage, error) {
	const framing = len(`{"type":"output-list","outputs":[]}`)
	page := boundLegacyPage{Type: "output-list"}
	size, omitted := framing, 0
	parser := s.Parsers[service]
	for i, item := range result.Answer.Outputs {
		if item == nil || len(item.Beef) == 0 {
			continue
		}
		output, err := s.reconstructLegacyOutput(ctx, service, parser, item, nil)
		if err != nil {
			continue
		}
		// A base64 script this large cannot fit even on an empty page.
		if framing+base64.StdEncoding.EncodedLen(len(output.OutputScript)) > int(routeguard.LookupAllowance) {
			omitted++
			continue
		}
		encoded, err := json.Marshal(output)
		if err != nil {
			return boundLegacyPage{}, err
		}
		if framing+len(encoded) > int(routeguard.LookupAllowance) {
			omitted++
			continue
		}
		entrySize := len(encoded)
		if len(page.Outputs) != 0 {
			entrySize++ // comma between outputs
		}
		if size+entrySize > int(routeguard.LookupAllowance) {
			position := result.Positions[i]
			result.Truncated, result.Next, result.Omitted = true, position.Cursor, position.Omitted
			break
		}
		page.Outputs = append(page.Outputs, encoded)
		if result.Terminal != nil {
			page.points = append(page.points, output.outpoint)
		}
		size += entrySize
	}
	result.Omitted += omitted
	return page, nil
}

// reconstructLegacyOutput parses an OutputListItem's BEEF, locates the
// admitted output at OutputIndex, and assembles the legacy
// AdmittedOutput record. Metadata is recovered by invoking the
// per-service ScriptParser; an unknown service or a parser that
// returns (nil, nil) yields an output record with no metadata field
// rather than an error.
func (s *Shim) reconstructLegacyOutput(
	ctx context.Context,
	service string,
	parser ScriptParser,
	item *lookup.OutputListItem,
	metadataOK *bool,
) (legacyAdmittedOutput, error) {
	if err := ctx.Err(); err != nil {
		return legacyAdmittedOutput{}, err
	}
	tx, err := transaction.NewTransactionFromBEEF(item.Beef)
	if err != nil {
		return legacyAdmittedOutput{}, fmt.Errorf("parse output beef: %w", err)
	}
	if int(item.OutputIndex) >= len(tx.Outputs) {
		return legacyAdmittedOutput{}, fmt.Errorf("OutputIndex %d out of range (tx has %d outputs)", item.OutputIndex, len(tx.Outputs))
	}
	out := tx.Outputs[item.OutputIndex]
	if out == nil {
		return legacyAdmittedOutput{}, errors.New("nil output at OutputIndex")
	}
	var scriptBytes []byte
	if out.LockingScript != nil {
		scriptBytes = out.LockingScript.Bytes()
	}

	topic := service
	if topics := s.ServiceTopics[service]; len(topics) == 1 {
		topic = topics[0]
	}
	legacy := legacyAdmittedOutput{
		outpoint:     transaction.Outpoint{Txid: *tx.TxID(), Index: item.OutputIndex},
		Txid:         tx.TxID().String(),
		Vout:         int(item.OutputIndex),
		Topic:        topic,
		OutputScript: scriptBytes,
		Satoshis:     out.Satoshis,
	}

	var meta json.RawMessage
	var metaErr error
	if metadata := s.Metadata[service]; metadata != nil {
		var ok bool
		meta, ok, metaErr = metadata(&transaction.Outpoint{Txid: *tx.TxID(), Index: item.OutputIndex})
		if !ok {
			meta = nil
		}
	} else if parser != nil {
		meta, metaErr = parser(scriptBytes)
	}
	if metaErr == nil {
		legacy.Metadata = meta
	} else if metadataOK != nil {
		*metadataOK = false
	}
	return legacy, nil
}
