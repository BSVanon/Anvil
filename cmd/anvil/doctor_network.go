package main

import (
	"strings"

	"github.com/BSVanon/Anvil/internal/chainnet"
	"github.com/BSVanon/Anvil/internal/config"
	"github.com/BSVanon/Anvil/internal/doctor"
)

// doctorNetworkResults is the bsv.network row: absent on mainnet; on testnet
// it lists each default provider or broadcaster that is off because testnet
// has no endpoint confirmed in that provider's own documentation and the
// operator set no base for it (internal/chainnet).
func doctorNetworkResults(cfg *config.Config) []doctor.Result {
	if cfg.BSV.ChainNetwork() == chainnet.Mainnet {
		return nil
	}
	off := networkProvidersOff(cfg)
	result := doctor.Result{ID: doctor.NetworkID, Status: doctor.StatusOK,
		Summary: "every default provider has a testnet endpoint or an operator base",
		Fields:  map[string]any{"network": string(chainnet.Testnet), "providers_off": off}}
	if len(off) > 0 {
		result.Status = doctor.StatusWarn
		result.Summary = "some default providers have no confirmed testnet endpoint and are off"
	}
	return []doctor.Result{result}
}

// networkProvidersOff names the providers with no base on this network.
func networkProvidersOff(cfg *config.Config) []string {
	chain := cfg.Chain()
	off := []string{}
	for _, p := range []struct{ name, base, operator string }{
		{"arc", chain.ARCURL, cfg.ARC.URL},
		{"bsv-broadcaster", chain.BSVBroadcasterURL, ""},
		{"whatsonchain", chain.WhatsOnChainURL, cfg.Providers.WhatsOnChainURL},
		{"bitails", chain.BitailsURL, cfg.Providers.BitailsURL},
		{"bananablocks", chain.BananaBlocksURL, cfg.Providers.BananaBlocksURL},
	} {
		if p.base == "" && p.operator == "" && !broadcasterNamed(cfg, p.name) {
			off = append(off, p.name)
		}
	}
	return off
}

func broadcasterNamed(cfg *config.Config, kind string) bool {
	for _, b := range cfg.ARC.Broadcasters {
		if b.Kind == kind && b.URL != "" {
			return true
		}
	}
	return false
}

// printNetworkDoctor prints the bsv.network row and returns 1 when it warns.
func printNetworkDoctor(cfg *config.Config) int {
	for _, result := range doctorNetworkResults(cfg) {
		off, _ := result.Fields["providers_off"].([]string)
		if result.Status == doctor.StatusWarn {
			warn("bsv.network = testnet: no confirmed testnet endpoint, so off until you set one: %s", strings.Join(off, ", "))
			return 1
		}
		pass("bsv.network = testnet: every default provider has a testnet endpoint or an operator base")
	}
	return 0
}
