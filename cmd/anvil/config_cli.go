package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"os"

	"github.com/BSVanon/Anvil/internal/config"
	"github.com/BSVanon/Anvil/internal/config/settings"
	"github.com/BSVanon/Anvil/internal/storage"
)

// cmdConfig exposes the same settings store used by the admin API.
func cmdConfig(args []string) {
	if len(args) == 0 {
		configUsage()
		return
	}
	subcommand, rest := args[0], args[1:]
	fs := flag.NewFlagSet("config "+subcommand, flag.ExitOnError)
	configPath := fs.String("config", defaultConfigPath(), "path to config file")
	base := fs.Bool("base", false, "edit the root-owned base config")
	changed := fs.Bool("changed", false, "show: list only keys that differ from the defaults")
	_ = fs.Parse(rest)
	positional := fs.Args()

	store := settings.NewStore(*configPath, config.Config{}, func(data []byte) (any, error) {
		return config.Parse(data)
	}).WithWriteCheck(storage.SettingsWriteCheck) // a storage cap the disk cannot hold is refused
	layer := settings.OverlayLayer
	if *base {
		layer = settings.BaseLayer
	}

	var value any
	var err error
	switch subcommand {
	case "show":
		if *base || len(positional) != 0 {
			fatal("usage: anvil config show [-config path] [--changed]")
		}
		if *changed {
			value, err = store.ShowChanged()
		} else {
			value, err = store.Show()
		}
	case "get":
		if *base || len(positional) != 1 {
			fatal("usage: anvil config get [-config path] section.key")
		}
		value, err = store.Get(positional[0])
	case "set":
		if len(positional) != 1 {
			fatal("usage: anvil config set [-config path] [--base] section.key=value")
		}
		if *base {
			assertRootFor("anvil config set --base")
		}
		value, err = store.SetAssignment(positional[0], layer)
	case "unset":
		if len(positional) != 1 {
			fatal("usage: anvil config unset [-config path] [--base] section.key")
		}
		if *base {
			assertRootFor("anvil config unset --base")
		}
		value, err = store.Unset(positional[0], layer)
	default:
		configUsage()
		return
	}
	if err != nil {
		fatal("config: " + withRootHint(err).Error())
	}
	encoder := json.NewEncoder(os.Stdout)
	encoder.SetIndent("", "  ")
	encoder.SetEscapeHTML(false)
	_ = encoder.Encode(value)
}

func configUsage() {
	fmt.Fprintln(os.Stderr, "usage: anvil config show|get|set|unset [-config path] [--base] [--changed] [section.key[=value]]")
}
