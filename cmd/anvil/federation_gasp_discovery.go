package main

import (
	"context"
	"encoding/json"
	"errors"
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
	shipHosts      func(context.Context, string) ([]federation.SHIPHost, error)
}

type gaspDiscoveryPolicyKey struct{}

func withGASPDiscoveryPolicy(ctx context.Context, policy gaspDiscoveryPolicy) context.Context {
	return context.WithValue(ctx, gaspDiscoveryPolicyKey{}, policy)
}

// discoverSHIPSyncPeers reads local SHIP records in mesh scope. In ship scope
// it queries ls_ship as in overlay-services Engine.ts:838-866 (480d77ad).
func discoverSHIPSyncPeers(ctx context.Context, eng *engine.Engine, topic string) ([]string, error) {
	policy, configured := ctx.Value(gaspDiscoveryPolicyKey{}).(gaspDiscoveryPolicy)
	if configured && policy.scope != config.GASPPeersSHIP {
		return discoverMeshSHIPSyncPeers(ctx, eng.HostingURL, topic, policy)
	}

	// Callers without a policy retain the lookup error behavior and accept no hosts.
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
	endpoints := make(map[string]struct{}, len(answer.Outputs))
	peers := make([]string, 0, len(answer.Outputs))
	self := api.CanonicalMeshIdentity(policy.self)
	for _, output := range answer.Outputs {
		domain, identity := advertisedSyncHost(output)
		identity = api.CanonicalMeshIdentity(identity)
		if _, seen := endpoints[domain]; domain == "" || seen || domain == eng.HostingURL || identity == "" || identity == self {
			continue
		}
		if !configured {
			continue
		}
		endpoints[domain] = struct{}{}
		peers = append(peers, domain)
	}
	return peers, nil
}

func discoverMeshSHIPSyncPeers(ctx context.Context, hostingURL, topic string, policy gaspDiscoveryPolicy) ([]string, error) {
	if policy.shipHosts == nil {
		return nil, errors.New("mesh GASP discovery requires a local SHIP host source")
	}
	hosts, err := policy.shipHosts(ctx, topic)
	if err != nil {
		return nil, err
	}
	var meshIdentities map[string]struct{}
	if policy.meshIdentities != nil {
		meshIdentities = policy.meshIdentities()
	}
	endpoints := make(map[string]struct{}, len(hosts))
	peers := make([]string, 0, len(hosts))
	self := api.CanonicalMeshIdentity(policy.self)
	for _, host := range hosts {
		domain := host.Domain
		identity := api.CanonicalMeshIdentity(host.IdentityKey)
		if _, seen := endpoints[domain]; domain == "" || seen || domain == hostingURL || identity == "" || identity == self {
			continue
		}
		if _, known := meshIdentities[identity]; !known {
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
