package main

import (
	"github.com/BSVanon/Anvil/internal/chainnet"
	"github.com/BSVanon/Anvil/internal/config"
	"github.com/BSVanon/Anvil/internal/config/settings"
)

// deployNetwork is the network an install's --set / ANVIL_SET assignments
// name with bsv.network, mainnet when none does. The last assignment wins,
// as it does when the assignments are applied. An assignment that does not
// parse, or a value that is not a network, is left to applyDeployAssignments
// and config.Parse to refuse.
func deployNetwork(assignments []string) chainnet.Network {
	network := chainnet.Mainnet
	for _, text := range assignments {
		assignment, err := settings.ParseAssignment(config.Config{}, text)
		if err != nil || assignment.Key != "bsv.network" {
			continue
		}
		value, _ := assignment.Value.(string)
		if n, err := chainnet.Parse(value); err == nil {
			network = n
		}
	}
	return network
}
