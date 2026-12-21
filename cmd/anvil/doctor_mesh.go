package main

import (
	"fmt"
	"net/netip"
	"net/url"
	"strings"

	"github.com/BSVanon/Anvil/internal/config"
	"github.com/BSVanon/Anvil/internal/doctor"
)

func fetchDoctorOperatorResponse(cfg *config.Config, apiURL string) map[string]interface{} {
	if cfg.API.AuthToken == "" {
		return nil
	}
	return doctorReportAdminGet(apiURL+"/admin/doctor", cfg.API.AuthToken)
}

func doctorLiveMeshPeers(cfg *config.Config, apiURL string, response map[string]interface{}, publicAvailable bool) {
	var count float64
	var observed bool
	switch {
	case response != nil:
		for _, result := range doctorOperatorResults(response) {
			if result.ID == "mesh.live_peers" && (result.Status == doctor.StatusOK || result.Status == doctor.StatusWarn) {
				count, observed = result.Fields["count"].(float64)
				break
			}
		}
		if !observed {
			skip("live mesh peers: operator count unavailable")
		}
	default:
		publicCount, state := doctorPublicMeshCount(apiURL)
		switch state {
		case meshCountObserved:
			count, observed = publicCount, true
		case meshCountWithheld:
			fmt.Println("  ℹ " + doctorMeshWithheldMessage)
		case meshStatusUnavailable:
			if !publicAvailable {
				skip("local mesh status: API not answering")
			}
		}
	}

	if observed && count > 0 {
		pass("live mesh peers: %d", int(count))
	} else if observed && len(cfg.Mesh.Seeds) > 0 {
		warn("live mesh peers: 0 — check firewall, seed config, and remote node health")
	}
}

const doctorMeshWithheldMessage = "live mesh peers: withheld on a closed node (operator report unavailable)"

type publicMeshCountState int

const (
	meshCountAbsent publicMeshCountState = iota
	meshCountObserved
	meshCountWithheld
	meshStatusUnavailable
)

func doctorPublicMeshCount(apiURL string) (float64, publicMeshCountState) {
	response := httpGet(apiURL + "/mesh/status")
	if response == nil {
		return 0, meshStatusUnavailable
	}
	mesh, _ := response["mesh"].(map[string]interface{})
	count, observed := mesh["peers"].(float64)
	if !observed {
		return 0, meshCountAbsent
	}
	// The public projection includes peer_list (even when empty) only if
	// the real topology is published. Private projections serialize a zero.
	if _, published := mesh["peer_list"]; !published && count == 0 {
		return 0, meshCountWithheld
	}
	return count, meshCountObserved
}

func meshSeedAPIs(seed string, groups ...[]string) []string {
	parsed, err := url.Parse(seed)
	var matches []string
	if err == nil && parsed.Hostname() != "" {
		for _, peers := range groups {
			for _, peer := range peers {
				endpoint, err := url.Parse(strings.TrimSpace(peer))
				if err == nil && (endpoint.Scheme == "http" || endpoint.Scheme == "https") &&
					sameSeedHost(endpoint.Hostname(), parsed.Hostname()) {
					matches = append(matches, strings.TrimRight(endpoint.String(), "/"))
				}
			}
		}
	}
	if len(matches) == 0 {
		if derived := meshSeedToAPI(seed); derived != "" {
			return []string{derived}
		}
	}
	return matches
}

func sameSeedHost(a, b string) bool {
	first, firstErr := netip.ParseAddr(a)
	second, secondErr := netip.ParseAddr(b)
	if firstErr == nil && secondErr == nil {
		return first == second
	}
	return strings.EqualFold(a, b)
}
