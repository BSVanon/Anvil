package main

import (
	"net/url"
	"strings"

	"github.com/BSVanon/Anvil/internal/config"
)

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
		raw = append(raw, class.Peers...)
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
	for _, api := range configuredBondAPIs(cfg) {
		status := httpGet(api + "/status")
		if status == nil {
			unreached++
			continue
		}
		checked++
		bond, _ := status["bond"].(map[string]interface{})
		minimum, _ := bond["min_sats"].(float64)
		if int(minimum) > largest {
			largest = int(minimum)
		}
	}
	return largest, checked, unreached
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
