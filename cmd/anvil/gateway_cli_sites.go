package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/BSVanon/Anvil/internal/gateway"
	"github.com/BSVanon/Anvil/internal/netguard"
	"github.com/BSVanon/Anvil/internal/sitesfile"
)

// cmdGatewaySite handles `anvil gateway site add|remove|list`. The sites
// file's own format, validation and concurrency-safe read-modify-write
// live in internal/sitesfile — this file is just the CLI's thin front
// end onto it, the same package a later daemon-side caller will import
// directly rather than shelling out to this binary.
func cmdGatewaySite(args []string) {
	if len(args) == 0 {
		printGatewayUsage()
		os.Exit(1)
	}
	if args[0] == "limits" {
		cmdGatewaySiteLimits(args[1:])
		return
	}
	if args[0] == "scope" {
		cmdGatewaySiteScope(args[1:])
		return
	}
	if args[0] == "dns" {
		cmdGatewaySiteDNS(args[1:])
		return
	}
	sub := args[0]
	opts, err := parseGatewaySiteFlags(sub, args[1:])
	if err != nil {
		printGatewayUsage()
		os.Exit(1)
	}

	cfg := loadGatewayConfigOrFatal(opts.configPath)
	if (sub == "list" && !opts.asJSON) || sub == "add" {
		networkConfigPath := ""
		if opts.configSet {
			networkConfigPath = opts.configPath
		}
		if err := configureNetworkForCLI(networkConfigPath); err != nil {
			fatal("net settings: " + err.Error())
		}
	}

	switch sub {
	case "list":
		if opts.asJSON {
			gatewaySiteListJSON(cfg.Gateway.SitesFile, gateway.RegistrationFile(cfg.Node.DataDir), gateway.OperatorSitesFile(cfg.Node.DataDir))
		} else {
			gatewaySiteList(cfg.Gateway.SitesFile, gateway.RegistrationFile(cfg.Node.DataDir), gateway.OperatorSitesFile(cfg.Node.DataDir))
		}
	case "add":
		assertRoot()
		gatewaySiteAdd(cfg.Gateway.SitesFile, cfg.Gateway.APIHost, opts.posArgs)
	case "remove":
		assertRoot()
		gatewaySiteRemove(cfg.Gateway.SitesFile, gateway.RegistrationFile(cfg.Node.DataDir), opts.posArgs, gateway.OperatorSitesFile(cfg.Node.DataDir))
	case "pin":
		assertRoot()
		gatewaySitePin(cfg.Gateway.SitesFile, gateway.RegistrationFile(cfg.Node.DataDir), gateway.OperatorSitesFile(cfg.Node.DataDir), opts.posArgs, opts.seq, opts.outpoint)
	case "unpin":
		assertRoot()
		gatewaySiteUnpin(cfg.Gateway.SitesFile, gateway.RegistrationFile(cfg.Node.DataDir), gateway.OperatorSitesFile(cfg.Node.DataDir), opts.posArgs)
	default:
		printGatewayUsage()
		os.Exit(1)
	}
}

type gatewaySiteFlags struct {
	configPath string
	configSet  bool
	asJSON     bool
	seq        int
	outpoint   string
	posArgs    []string
}

func parseGatewaySiteFlags(sub string, args []string) (gatewaySiteFlags, error) {
	// flag.FlagSet stops at its first positional. The documented pin syntax
	// puts ENTRY first, so move that one entry behind its selector flags.
	if sub == "pin" && len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		args = append(append([]string(nil), args[1:]...), args[0])
	}
	fs := flag.NewFlagSet("gateway site "+sub, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	configPath := fs.String("config", defaultConfigPath(), "path to config file")
	asJSON := fs.Bool("json", false, "print machine-readable site entries")
	seq := fs.Int("seq", -1, "pin to a tracked spend sequence")
	outpoint := fs.String("outpoint", "", "pin to a tracked outpoint")
	if err := fs.Parse(args); err != nil {
		return gatewaySiteFlags{}, err
	}
	return gatewaySiteFlags{configPath: *configPath, configSet: flagWasSet(fs, "config"), asJSON: *asJSON, seq: *seq, outpoint: *outpoint, posArgs: fs.Args()}, nil
}

func gatewaySiteListJSON(path, registrationPath string, operatorPaths ...string) {
	entries, err := gatewaySiteEntries(path, registrationPath, operatorPaths...)
	if err != nil {
		fatal("sites file: " + err.Error())
	}
	type site struct {
		Kind             string `json:"kind"`
		Value            string `json:"value"`
		Source           string `json:"source"`
		Pin              string `json:"pin"`
		ResolvedOutpoint string `json:"resolved_outpoint"`
		ResolutionStatus string `json:"resolution_status"`
	}
	result := make([]site, 0, len(entries))
	for _, entry := range entries {
		source := "operator"
		if entry.operator {
			source = "overlay"
		} else if entry.registered {
			source = "registration"
		}
		status := "none"
		if entry.Pin.Kind != "" {
			status = "unresolved"
		}
		result = append(result, site{Kind: entry.Kind, Value: entry.Value, Source: source, Pin: entry.Pin.String(), ResolutionStatus: status})
	}
	encoder := json.NewEncoder(os.Stdout)
	encoder.SetIndent("", "  ")
	_ = encoder.Encode(result)
}

type gatewaySiteEntry struct {
	sitesfile.Entry
	registered bool
	operator   bool
}

func gatewaySiteEntries(path, registrationPath string, operatorPaths ...string) ([]gatewaySiteEntry, error) {
	operator, err := sitesfile.Read(path)
	if err != nil {
		return nil, err
	}
	registered, err := sitesfile.Read(registrationPath)
	if err != nil {
		return nil, err
	}
	var overlay []sitesfile.Entry
	if len(operatorPaths) > 0 {
		overlay, err = sitesfile.Read(operatorPaths[0])
		if err != nil {
			return nil, err
		}
	}
	entries := make([]gatewaySiteEntry, 0, len(operator)+len(overlay)+len(registered))
	for _, entry := range operator {
		entries = append(entries, gatewaySiteEntry{Entry: entry})
	}
	for _, entry := range overlay {
		entries = append(entries, gatewaySiteEntry{Entry: entry, operator: true})
	}
	for _, entry := range registered {
		entries = append(entries, gatewaySiteEntry{Entry: entry, registered: true})
	}
	return entries, nil
}

func gatewaySiteList(path, registrationPath string, operatorPaths ...string) {
	entries, err := gatewaySiteEntries(path, registrationPath, operatorPaths...)
	if err != nil {
		fatal("sites file: " + err.Error())
	}
	if len(entries) == 0 {
		fmt.Println("no sites configured")
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	for _, e := range entries {
		pin := e.Pin.String()
		if pin != "" {
			pin = "  (" + pin + ")"
		}
		if e.Kind == "domain" {
			if e.registered {
				fmt.Printf("domain %s  (registered; %s)%s\n", e.Value, liveTXTStatus(ctx, e.Value), pin)
			} else if e.operator {
				fmt.Printf("domain %s  (operator overlay; %s)%s\n", e.Value, liveTXTStatus(ctx, e.Value), pin)
			} else {
				fmt.Printf("domain %s  (%s)%s\n", e.Value, liveTXTStatus(ctx, e.Value), pin)
			}
		} else {
			if e.operator {
				fmt.Printf("origin %s  (operator overlay)%s\n", e.Value, pin)
			} else {
				fmt.Printf("origin %s%s\n", e.Value, pin)
			}
		}
	}
}

func gatewaySitePin(path, registrationPath, overlayPath string, posArgs []string, seq int, outpoint string) {
	if len(posArgs) != 1 || (seq >= 0) == (outpoint != "") {
		fatal("usage: anvil gateway site pin <domain|origin> (--seq N | --outpoint TXID_VOUT)")
	}
	entry, err := sitesfile.ParseEntry(posArgs[0])
	if err != nil {
		fatal("invalid site entry")
	}
	entries, err := gatewaySiteEntries(path, registrationPath, overlayPath)
	if err != nil {
		fatal("sites unavailable")
	}
	found := false
	for _, existing := range entries {
		if existing.Kind == entry.Kind && existing.Value == entry.Value {
			found = true
			break
		}
	}
	if !found {
		fatal("site not configured")
	}
	pin, err := sitesfile.ParsePin("pin-seq", fmt.Sprint(seq))
	if outpoint != "" {
		pin, err = sitesfile.ParsePin("pin-outpoint", outpoint)
	}
	if err != nil {
		fatal("invalid pin")
	}
	if err := sitesfile.SetPin(overlayPath, entry, pin); err != nil {
		fatal("pin unavailable")
	}
	fmt.Println("no restart needed — the gateway hot-reloads the sites file")
}

func gatewaySiteUnpin(path, registrationPath, overlayPath string, posArgs []string) {
	if len(posArgs) != 1 {
		fatal("usage: anvil gateway site unpin <domain|origin>")
	}
	entry, err := sitesfile.ParseEntry(posArgs[0])
	if err != nil {
		fatal("invalid site entry")
	}
	entries, err := gatewaySiteEntries(path, registrationPath, overlayPath)
	if err != nil {
		fatal("sites unavailable")
	}
	for _, existing := range entries {
		if existing.Kind == entry.Kind && existing.Value == entry.Value {
			if sitesfile.SetPin(overlayPath, entry, sitesfile.Pin{}) != nil {
				fatal("pin unavailable")
			}
			fmt.Println("no restart needed — the gateway hot-reloads the sites file")
			return
		}
	}
	fatal("site not configured")
}

// gatewaySiteAddEntry is gatewaySiteAdd's error-returning core: parses
// posArgs[0] and adds it to path's sites file, applying apiHost's
// reservation exactly as sitesfile.Add implements it. Split out from
// gatewaySiteAdd's fatal() call so the wiring from a loaded config's
// cfg.Gateway.APIHost through to that refusal is a real, test-asserted
// path (cmd/anvil/gateway_cli_sites_test.go) rather than something only
// a manual CLI run would catch.
func gatewaySiteAddEntry(path, apiHost string, posArgs []string) (sitesfile.Entry, error) {
	if len(posArgs) != 1 {
		return sitesfile.Entry{}, fmt.Errorf("usage: anvil gateway site add <domain|origin>")
	}
	entry, err := sitesfile.ParseEntry(posArgs[0])
	if err != nil {
		return sitesfile.Entry{}, err
	}
	if err := sitesfile.Add(path, entry, apiHost); err != nil {
		return sitesfile.Entry{}, err
	}
	return entry, nil
}

// gatewaySiteAdd adds posArgs[0] to path's sites file. apiHost is this
// node's already-resolved [gateway] api_host (config.Load's own
// resolution rule: the explicit value, otherwise the host of [node]
// public_url) — sitesfile.Add refuses a domain entry that equals it,
// since the API handler always wins that Host match and such an entry
// could never actually be served.
func gatewaySiteAdd(path, apiHost string, posArgs []string) {
	entry, err := gatewaySiteAddEntry(path, apiHost, posArgs)
	if err != nil {
		fatal(err.Error())
	}
	fmt.Printf("added %s %s\n", entry.Kind, entry.Value)
	if entry.Kind == "domain" {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		fmt.Println(liveTXTStatus(ctx, entry.Value))
	}
	fmt.Println("no restart needed — the gateway hot-reloads the sites file")
}

func gatewaySiteRemoveEntry(path, registrationPath string, posArgs []string, operatorPaths ...string) (sitesfile.Entry, bool, error) {
	if len(posArgs) != 1 {
		return sitesfile.Entry{}, false, fmt.Errorf("usage: anvil gateway site remove <domain|origin>")
	}
	entry, err := sitesfile.ParseEntry(posArgs[0])
	if err != nil {
		return sitesfile.Entry{}, false, err
	}
	operatorRemoved, err := sitesfile.Remove(path, entry)
	if err != nil {
		return sitesfile.Entry{}, false, err
	}
	overlayRemoved := false
	if len(operatorPaths) > 0 {
		overlayRemoved, err = sitesfile.Remove(operatorPaths[0], entry)
		if err != nil {
			return sitesfile.Entry{}, false, err
		}
	}
	registeredRemoved, err := sitesfile.Remove(registrationPath, entry)
	if err != nil {
		return sitesfile.Entry{}, false, err
	}
	return entry, operatorRemoved || overlayRemoved || registeredRemoved, nil
}

func gatewaySiteRemove(path, registrationPath string, posArgs []string, operatorPaths ...string) {
	entry, removed, err := gatewaySiteRemoveEntry(path, registrationPath, posArgs, operatorPaths...)
	if err != nil {
		fatal(err.Error())
	}
	if removed {
		fmt.Printf("removed %s %s\n", entry.Kind, entry.Value)
	} else {
		fmt.Printf("%s %s was not in the sites file\n", entry.Kind, entry.Value)
	}
}

// liveTXTStatus resolves domain's _ordfs TXT record right now — a fresh
// Resolver, not internal/gateway's own request-serving cache, since this
// is a one-shot operator diagnostic, not traffic — and returns a one-line
// human description.
func liveTXTStatus(ctx context.Context, domain string) string {
	if !netguard.LocalDNSAllowed() {
		return "local DNS is off in `all` mode"
	}
	resolver := gateway.NewResolver(gateway.ResolverConfig{})
	origin, ok := resolver.Lookup(ctx, domain, false)
	if !ok {
		return "no _ordfs TXT record found"
	}
	return "ordfs=" + origin
}
