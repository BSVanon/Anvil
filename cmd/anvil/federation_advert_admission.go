package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"time"

	"github.com/BSVanon/Anvil/internal/netguard"
	"github.com/BSVanon/Anvil/internal/nodepost"
	"github.com/BSVanon/Anvil/internal/overlay/federation"
	"github.com/BSVanon/Anvil/internal/overlay/peerhygiene"
	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/overlay"
	"github.com/bsv-blockchain/go-sdk/overlay/lookup"
	"github.com/bsv-blockchain/go-sdk/transaction"
)

// advertLookupTimeout bounds the one confirming lookup of an empty entry.
const advertLookupTimeout = 15 * time.Second

// Fixed codes for a delivery that did not count. Errors name the tracker host
// and one of these, never anything the tracker sent.
const (
	codeAdvertUnreadable  = "advert_unreadable"
	codeSteakMalformed    = "steak_malformed"
	codeSteakTopicMissing = "steak_topic_missing"
	codeLookupFailed      = "lookup_failed"
	codeLookupNotListed   = "lookup_not_listed"
)

// advertOutput is one SHIP or SLAP advert output of the transaction sent, with
// the engine topic and lookup service that carry it.
type advertOutput struct {
	topic, lookup string
	index         uint32
	ad            advertFields
}

type advertFields struct{ identityKey, domain, topicOrService string }

func advertNotAdmitted(tracker, code string) error {
	return fmt.Errorf("%w: tracker %s: %s", nodepost.ErrNotAdmitted, advertTrackerHost(tracker), code)
}

func advertTrackerHost(tracker string) string {
	if u, err := url.Parse(tracker); err == nil && u.Hostname() != "" {
		return u.Hostname()
	}
	return "unknown"
}

// advertOutputs decodes the SHIP and SLAP advert outputs the BEEF's
// transaction creates, each with the topic that admits it: an output decodes
// as one by federation.ParseAdvertisement (go-sdk's admin-token decoder), and
// its protocol picks tm_ship or tm_slap. A withdrawal creates none.
func advertOutputs(beef []byte) (*chainhash.Hash, []advertOutput, error) {
	tx, err := transaction.NewTransactionFromBEEF(beef)
	if err != nil {
		return nil, nil, err
	}
	var outputs []advertOutput
	for index, output := range tx.Outputs {
		if output == nil {
			continue
		}
		ad, err := federation.ParseAdvertisement(output.LockingScript)
		if err != nil {
			continue
		}
		topic, service := "tm_ship", "ls_ship"
		if ad.Protocol == overlay.ProtocolSLAP {
			topic, service = "tm_slap", "ls_slap"
		}
		outputs = append(outputs, advertOutput{topic: topic, lookup: service, index: uint32(index),
			ad: advertFields{identityKey: ad.IdentityKey, domain: ad.Domain, topicOrService: ad.TopicOrService}})
	}
	return tx.TxID(), outputs, nil
}

// confirmAdvertAdmission decides whether a tracker's 2xx counts as delivery.
// Each topic sent counts iff the STEAK's entry for it lists the advert output
// index (OutputsToAdmit). An entry that is present but empty is what both
// canonical engines answer to a transaction they already applied, so the
// outputs it does not list are confirmed by one lookup per lookup service on
// the same tracker. A transaction with no advert output for any topic sent (a
// withdrawal) has nothing to admit and counts. A topic of a mixed advert that
// is not admitted fails the whole delivery: the journal tracks one flag per
// tracker, and the retry sends all topics again, when the admitted one comes
// back as an empty entry and is confirmed by lookup.
func confirmAdvertAdmission(ctx context.Context, tagged overlay.TaggedBEEF, tracker string, body []byte) error {
	txid, outputs, err := advertOutputs(tagged.Beef)
	if err != nil {
		return advertNotAdmitted(tracker, codeAdvertUnreadable)
	}
	outputs = slices.DeleteFunc(outputs, func(o advertOutput) bool { return !slices.Contains(tagged.Topics, o.topic) })
	if len(outputs) == 0 {
		return nil
	}
	var steak overlay.Steak
	if err := json.Unmarshal(body, &steak); err != nil {
		return advertNotAdmitted(tracker, codeSteakMalformed)
	}
	var unlisted []advertOutput
	for _, output := range outputs {
		entry := steak[output.topic]
		if entry == nil {
			return advertNotAdmitted(tracker, codeSteakTopicMissing)
		}
		if !slices.Contains(entry.OutputsToAdmit, output.index) {
			unlisted = append(unlisted, output)
		}
	}
	for _, service := range []string{"ls_ship", "ls_slap"} {
		var asked []advertOutput
		for _, output := range unlisted {
			if output.lookup == service {
				asked = append(asked, output)
			}
		}
		if len(asked) == 0 {
			continue
		}
		listed, err := lookupAdvertOutputs(ctx, tracker, service, asked, txid)
		if err != nil {
			// A fixed class only (timeout, dns, refused...), never the raw error.
			return fmt.Errorf("tracker %s: %s (%s)", advertTrackerHost(tracker), codeLookupFailed, netguard.ErrorClass(err))
		}
		for _, output := range asked {
			if !listed[output.index] {
				return advertNotAdmitted(tracker, codeLookupNotListed)
			}
		}
	}
	return nil
}

// advertLookupQuery is the canonical ls_ship / ls_slap query for this node's
// advert outputs: go-overlay-discovery-services v0.3.4 pkg/types SHIPQuery
// (domain, topics, identityKey) and SLAPQuery (domain, service, identityKey),
// the lookup services go-overlay-services v1.3.1 mounts. SHIP's topics filter
// is a set, so one query covers every output; SLAP's service is one name, so
// it is sent only when the outputs name a single service.
func advertLookupQuery(service string, outputs []advertOutput) ([]byte, error) {
	first := outputs[0].ad
	query := map[string]any{"domain": first.domain, "identityKey": first.identityKey}
	names := make([]string, 0, len(outputs))
	for _, output := range outputs {
		if !slices.Contains(names, output.ad.topicOrService) {
			names = append(names, output.ad.topicOrService)
		}
	}
	slices.Sort(names)
	if service == "ls_ship" {
		query["topics"] = names
	} else if len(names) == 1 {
		query["service"] = names[0]
	}
	return json.Marshal(query)
}

// lookupAdvertOutputs asks the tracker once, through the bounded lookup
// facilitator on the guarded public client, and returns which of the outputs
// of txid the answer lists. The tracker's answer is never logged.
func lookupAdvertOutputs(ctx context.Context, tracker, service string, outputs []advertOutput, txid *chainhash.Hash) (map[uint32]bool, error) {
	query, err := advertLookupQuery(service, outputs)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, advertLookupTimeout)
	defer cancel()
	facilitator := &peerhygiene.BoundedFacilitator{Client: advertLookupClient()}
	answer, err := facilitator.Lookup(ctx, tracker, &lookup.LookupQuestion{Service: service, Query: query})
	if err != nil {
		return nil, err
	}
	if answer == nil || answer.Type != lookup.AnswerTypeOutputList {
		return nil, errors.New("not an output list")
	}
	listed := make(map[uint32]bool, len(answer.Outputs))
	for _, item := range answer.Outputs {
		if item == nil {
			continue
		}
		// The item's own transaction (ParseBeef's subject), not an ancestor.
		if _, _, subject, err := transaction.ParseBeef(item.Beef); err == nil && subject != nil && subject.IsEqual(txid) {
			listed[item.OutputIndex] = true
		}
	}
	return listed, nil
}

// advertLookupClient is the guarded public client; a variable so no test
// needs more than netguard.SetRoundTripperForTest.
var advertLookupClient = func() *http.Client { return netguard.PublicClient(netguard.Options{}) }
