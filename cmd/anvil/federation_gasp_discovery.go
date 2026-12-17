package main

import (
	"context"
	"encoding/json"
	"time"

	"github.com/BSVanon/Anvil/internal/api"
	"github.com/BSVanon/Anvil/internal/config"
	"github.com/BSVanon/Anvil/internal/overlay/federation"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-sdk/overlay"
	"github.com/bsv-blockchain/go-sdk/overlay/lookup"
	"github.com/bsv-blockchain/go-sdk/transaction"
)

// shipDiscoveryTimeout is the pinned engine's lookup bound (engine.go:1030).
const shipDiscoveryTimeout = 60 * time.Second

type gaspDiscoveryPolicy struct {
	scope          string
	self           string
	meshIdentities func() map[string]struct{}
}

type gaspDiscoveryPolicyKey struct{}

func withGASPDiscoveryPolicy(ctx context.Context, policy gaspDiscoveryPolicy) context.Context {
	return context.WithValue(ctx, gaspDiscoveryPolicyKey{}, policy)
}

// discoverSHIPSyncPeers follows overlay-services Engine.ts:838-866 (480d77ad):
// query ls_ship for any SHIP-configured topic and accept SHIP advertisements.
// Anvil also excludes its own identity after a URL change, and defaults to
// mesh identities. Scope ship opts into the canonical set of remote hosts.
func discoverSHIPSyncPeers(ctx context.Context, eng *engine.Engine, topic string) ([]string, error) {
	query, err := json.Marshal(struct {
		Topics []string `json:"topics"`
	}{Topics: []string{topic}})
	if err != nil {
		return nil, err
	}
	timeoutCtx, cancel := context.WithTimeout(ctx, shipDiscoveryTimeout)
	defer cancel()
	answer, err := eng.LookupResolver.Query(timeoutCtx, &lookup.LookupQuestion{Service: "ls_ship", Query: query})
	if err != nil {
		return nil, err
	}
	if answer == nil || answer.Type != lookup.AnswerTypeOutputList || len(answer.Outputs) == 0 {
		return nil, nil
	}
	policy, _ := ctx.Value(gaspDiscoveryPolicyKey{}).(gaspDiscoveryPolicy)
	var meshIdentities map[string]struct{}
	if policy.scope != config.GASPPeersSHIP && policy.meshIdentities != nil {
		meshIdentities = policy.meshIdentities()
	}
	endpoints := make(map[string]struct{}, len(answer.Outputs))
	peers := make([]string, 0, len(answer.Outputs))
	self := api.CanonicalMeshIdentity(policy.self)
	for _, output := range answer.Outputs {
		domain, identity := advertisedSyncHost(output)
		identity = api.CanonicalMeshIdentity(identity)
		if _, seen := endpoints[domain]; domain == "" || seen || domain == eng.HostingURL || identity == "" || identity == self {
			continue
		}
		if _, known := meshIdentities[identity]; policy.scope != config.GASPPeersSHIP && !known {
			continue
		}
		endpoints[domain] = struct{}{}
		peers = append(peers, domain)
	}
	return peers, nil
}

func advertisedSyncHost(output *lookup.OutputListItem) (domain, identity string) {
	if output == nil {
		return "", ""
	}
	beef, _, txid, err := transaction.ParseBeef(output.Beef)
	if err != nil || txid == nil {
		return "", ""
	}
	tx := beef.FindTransactionByHash(txid)
	if tx == nil || len(tx.Outputs) <= int(output.OutputIndex) {
		return "", ""
	}
	out := tx.Outputs[output.OutputIndex]
	if out == nil {
		return "", ""
	}
	advertisement, err := federation.ParseAdvertisement(out.LockingScript)
	if err != nil || advertisement.Protocol != overlay.ProtocolSHIP {
		return "", ""
	}
	return advertisement.Domain, advertisement.IdentityKey
}
