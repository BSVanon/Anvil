package main

import "github.com/BSVanon/Anvil/internal/config"

func reportDoctorConnectedPeers(cfg *config.Config, apiURL string) {
	if cfg.API.AuthToken == "" {
		warn("can't check connected peers: no API auth token is configured")
		return
	}
	peers, ok := doctorOperatorPeerCount(apiURL, cfg.API.AuthToken)
	if !ok {
		warn("can't check connected peers through authenticated /admin/node")
	} else if peers == 0 {
		warn("mesh has zero connected peers")
	} else {
		pass("mesh connected peers: %d", peers)
	}
}

func doctorOperatorPeerCount(apiURL, token string) (int, bool) {
	node := httpGetAuth(apiURL+"/admin/node", token)
	peers, ok := node["peers"].([]interface{})
	return len(peers), ok
}
