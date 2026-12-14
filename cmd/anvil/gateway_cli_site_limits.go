package main

import (
	"flag"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/BSVanon/Anvil/internal/gateway"
	"github.com/BSVanon/Anvil/internal/sitesfile"
)

func cmdGatewaySiteLimits(args []string) {
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		args = append(append([]string(nil), args[1:]...), args[0])
	}
	fs := flag.NewFlagSet("gateway site limits", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	configPath := fs.String("config", defaultConfigPath(), "path to config file")
	maxDepth := fs.Int("max-depth", 0, "maximum reference depth")
	maxOutpoints := fs.Int("max-outpoints", 0, "maximum reachable outpoints")
	maxBytes := fs.Int64("max-bytes", 0, "maximum fetched bytes")
	clear := fs.Bool("clear", false, "clear the per-site override")
	if err := fs.Parse(args); err != nil || len(fs.Args()) != 1 {
		fatal("usage: anvil gateway site limits <entry> [--max-depth N] [--max-outpoints N] [--max-bytes N] | --clear")
	}
	limits := gateway.SiteScopeLimits{}
	if flagWasSet(fs, "max-depth") {
		limits.MaxDepth = maxDepth
	}
	if flagWasSet(fs, "max-outpoints") {
		limits.MaxOutpoints = maxOutpoints
	}
	if flagWasSet(fs, "max-bytes") {
		limits.MaxBytes = maxBytes
	}
	if *clear == !limits.Empty() {
		fatal("choose --clear or at least one scope limit")
	}
	if err := gateway.ValidateSiteScopeLimits(limits); err != nil {
		fatal(err.Error())
	}
	cfg := loadGatewayConfigOrFatal(*configPath)
	assertRoot()
	entry, err := sitesfile.ParseEntry(fs.Args()[0])
	if err != nil {
		fatal("invalid site entry")
	}
	if err := gatewaySiteLimitsChange(cfg.Gateway.SitesFile, gateway.RegistrationFile(cfg.Node.DataDir), gateway.OperatorSitesFile(cfg.Node.DataDir), gateway.SiteLimitsFile(cfg.Node.DataDir), entry, limits, *clear); err != nil {
		fatal(err.Error())
	}
	if *clear {
		fmt.Println("cleared site scope limits")
	} else {
		fmt.Println("updated site scope limits")
	}
	fmt.Fprintln(os.Stdout, "no restart needed — the gateway hot-reloads site scope limits")
}

func gatewaySiteLimitsChange(rootPath, registrationPath, overlayPath, limitsPath string, entry sitesfile.Entry, limits gateway.SiteScopeLimits, clear bool) error {
	entries, err := gatewaySiteEntries(rootPath, registrationPath, overlayPath)
	if err != nil {
		return fmt.Errorf("sites unavailable")
	}
	found := false
	for _, current := range entries {
		if current.Kind == entry.Kind && current.Value == entry.Value {
			found = true
			break
		}
	}
	if !found {
		return fmt.Errorf("site not configured")
	}
	if clear {
		removed, err := gateway.RemoveSiteLimits(limitsPath, entry)
		if err != nil {
			return fmt.Errorf("site limits unavailable")
		}
		if !removed {
			return fmt.Errorf("site scope limits not configured")
		}
		return nil
	}
	if limits.Empty() {
		return fmt.Errorf("at least one scope limit is required")
	}
	if err := gateway.ValidateSiteScopeLimits(limits); err != nil {
		return err
	}
	if err := gateway.SetSiteLimits(limitsPath, entry, limits); err != nil {
		return fmt.Errorf("site limits unavailable")
	}
	return nil
}
