package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"net/url"
	"os"
	"strings"
)

const gatewaySiteDNSUsage = "usage: anvil gateway site dns <entry> [--json] [--fresh] [--config path]"

func cmdGatewaySiteDNS(args []string) {
	if err := runGatewaySiteDNS(os.Stdout, args); err != nil {
		fatal("gateway site dns: " + err.Error())
	}
}

func runGatewaySiteDNS(out io.Writer, args []string) error {
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		args = append(append([]string(nil), args[1:]...), args[0])
	}
	fs := flag.NewFlagSet("gateway site dns", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	configPath := fs.String("config", defaultConfigPath(), "path to config file")
	asJSON := fs.Bool("json", false, "print route JSON")
	fresh := fs.Bool("fresh", false, "request a fresh DNS check")
	if err := fs.Parse(args); err != nil || fs.NArg() != 1 || fs.Arg(0) == "" {
		return errors.New(gatewaySiteDNSUsage)
	}
	cfg, err := loadConfigCLI(*configPath)
	if err != nil {
		return fmt.Errorf("config: %w", err)
	}
	if cfg.API.AuthToken == "" {
		return errors.New("api.auth_token is not set; the DNS command uses the operator token")
	}
	entry := url.PathEscape(fs.Arg(0))
	if entry == "." || entry == ".." {
		entry = strings.ReplaceAll(entry, ".", "%2E")
	}
	path := "/admin/sites/" + entry + "/dns"
	if *fresh {
		path += "?fresh=1"
	}
	result, raw, status, _, err := gatewaySiteReadRequest(cfg, path)
	if err != nil {
		return err
	}
	if err := gatewaySiteReadError(path, status, result); err != nil {
		return err
	}
	if *asJSON {
		_, err := out.Write(raw)
		return err
	}
	_, err = fmt.Fprintf(out, "%s DNS (checked %s, cached %t)\nA: %v\nAAAA: %v\nTXT: %q\nNode IPs: %v\nIncludes this node: %t\n",
		result["domain"], result["checked_at"], result["cached"], result["a"], result["aaaa"], result["txt"], result["self_ips"], result["includes_self"])
	if err == nil && result["error"] != "" {
		_, err = fmt.Fprintf(out, "DNS error: %s\n", result["error"])
	}
	return err
}
