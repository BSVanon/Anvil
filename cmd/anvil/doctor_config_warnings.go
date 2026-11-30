package main

import "github.com/BSVanon/Anvil/internal/config"

func doctorConfigWarnings(cfg *config.Config) {
	for _, warning := range cfg.Warnings {
		warn("%s", warning)
	}
}
