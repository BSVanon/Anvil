package main

import (
	"context"
	"encoding/json"
	"io"
	"math"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/BSVanon/Anvil/internal/config"
)

// Bond probes ask configured peers for their bond minimum. They are bounded so
// a doctor or wallet summary never waits on, or reads without limit from, a
// peer: at most maxBondProbePeers peers, all probed at once under one
// bondProbeDeadline, each answer read through maxBondProbeBody. A peer that
// answers late or with more than that counts as unreachable.
const (
	maxBondProbePeers = 16
	bondProbeDeadline = 5 * time.Second
	maxBondProbeBody  = 64 << 10
)

// bondProbeClient returns the client one bond probe uses.
var bondProbeClient = func(rawURL string) *http.Client { return probeHTTP(rawURL, bondProbeDeadline) }

type bondDisplay struct {
	HeldSats       uint64 `json:"held_sats"`
	RequiredSats   int    `json:"required_sats"`
	PeersChecked   int    `json:"peers_checked"`
	PeersUnreached int    `json:"peers_unreached"`
}

func basketSatoshis(answer walletOutputsAnswer) uint64 {
	var total uint64
	for _, output := range answer.Outputs {
		total += output.Satoshis
	}
	return total
}

func configuredBondAPIs(cfg *config.Config) []string {
	raw := make([]string, 0, len(cfg.Mesh.Seeds)+len(cfg.Peers.Seeds)+len(cfg.Overlay.NamedPeers))
	raw = append(raw, cfg.Mesh.Seeds...)
	for _, class := range cfg.Mesh.Classes {
		for _, peer := range class.Peers {
			// A class peer is key or key@wss://endpoint; a key alone names
			// no endpoint to probe.
			if _, endpoint, err := config.ParseMeshClassPeer(peer); err == nil && endpoint != "" {
				raw = append(raw, endpoint)
			}
		}
	}
	raw = append(raw, cfg.Peers.Seeds...)
	raw = append(raw, cfg.Overlay.NamedPeers...)
	seen := make(map[string]struct{}, len(raw))
	apis := make([]string, 0, len(raw))
	for _, peer := range raw {
		api := strings.TrimRight(peer, "/")
		if strings.HasPrefix(api, "ws://") || strings.HasPrefix(api, "wss://") {
			api = meshSeedToAPI(api)
		} else if parsed, err := url.Parse(api); err == nil && parsed.Scheme != "" && parsed.Host != "" {
			parsed.Path, parsed.RawPath, parsed.RawQuery, parsed.Fragment = "", "", "", ""
			api = strings.TrimRight(parsed.String(), "/")
		}
		if api == "" {
			continue
		}
		if _, duplicate := seen[api]; duplicate {
			continue
		}
		seen[api] = struct{}{}
		apis = append(apis, api)
	}
	return apis
}

func peerBondRequirement(cfg *config.Config) (largest, checked, unreached int) {
	apis := configuredBondAPIs(cfg)
	if len(apis) > maxBondProbePeers {
		apis = apis[:maxBondProbePeers]
	}
	ctx, cancel := context.WithTimeout(context.Background(), bondProbeDeadline)
	defer cancel()
	minimums := make([]int, len(apis))
	var wg sync.WaitGroup
	for i, api := range apis {
		wg.Add(1)
		go func() {
			defer wg.Done()
			minimums[i] = probeBondMinimum(ctx, api)
		}()
	}
	wg.Wait()
	for _, minimum := range minimums {
		if minimum < 0 {
			unreached++
			continue
		}
		checked++
		largest = max(largest, minimum)
	}
	return largest, checked, unreached
}

// probeBondMinimum returns api's bond minimum, 0 when it states none, or -1
// when it cannot be read within ctx and maxBondProbeBody.
func probeBondMinimum(ctx context.Context, api string) int {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, api+"/status", nil)
	if err != nil {
		return -1
	}
	resp, err := bondProbeClient(api).Do(req)
	if err != nil {
		return -1
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return -1
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxBondProbeBody+1))
	if err != nil || len(body) > maxBondProbeBody {
		return -1
	}
	var status struct {
		Bond struct {
			MinSats float64 `json:"min_sats"`
		} `json:"bond"`
	}
	if json.Unmarshal(body, &status) != nil {
		return -1
	}
	switch minimum := status.Bond.MinSats; {
	case minimum <= 0 || math.IsNaN(minimum):
		return 0
	case minimum >= math.MaxInt32:
		return math.MaxInt32
	default:
		return int(minimum)
	}
}

func doctorBondDisplay(cfg *config.Config, apiURL, token string) {
	answer := httpGetAuth(apiURL+"/wallet/outputs?basket=bond", token)
	if answer == nil {
		warn("bond pot unavailable")
		return
	}
	held := uint64(0)
	if outputs, ok := answer["outputs"].([]interface{}); ok {
		for _, item := range outputs {
			output, _ := item.(map[string]interface{})
			satoshis, _ := output["satoshis"].(float64)
			held += uint64(satoshis)
		}
	}
	required, checked, unreached := peerBondRequirement(cfg)
	if required > 0 && held < uint64(required) {
		warn("bond pot: %d sats held; largest peer requirement: %d sats", held, required)
	} else {
		pass("bond pot: %d sats held; largest peer requirement: %d sats", held, required)
	}
	if checked+unreached > 0 {
		pass("bond requirements checked: %d peer(s), %d unreachable", checked, unreached)
	}
}
