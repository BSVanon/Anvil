package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"

	"github.com/BSVanon/Anvil/internal/config"
)

const ohttpUsage = "usage: anvil ohttp status|rotate [-json] [-config path]"

func cmdOHTTP(args []string) {
	value, asJSON, err := runOHTTP(args)
	if err != nil {
		fatal("ohttp: " + err.Error())
	}
	if asJSON {
		encoder := json.NewEncoder(os.Stdout)
		encoder.SetIndent("", "  ")
		_ = encoder.Encode(value)
		return
	}
	printOHTTPResult(os.Stdout, value)
}

func runOHTTP(args []string) (map[string]any, bool, error) {
	if len(args) == 0 {
		return nil, false, errors.New(ohttpUsage)
	}
	sub := args[0]
	fs := flag.NewFlagSet("ohttp "+sub, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	configPath := fs.String("config", defaultConfigPath(), "path to config file")
	asJSON := fs.Bool("json", false, "print JSON")
	if err := fs.Parse(args[1:]); err != nil || len(fs.Args()) != 0 {
		return nil, false, errors.New(ohttpUsage)
	}
	method, path := http.MethodGet, "/admin/ohttp"
	if sub == "rotate" {
		method, path = http.MethodPost, "/admin/ohttp/rotate"
	} else if sub != "status" {
		return nil, false, errors.New(ohttpUsage)
	}
	cfg, err := config.Load(*configPath)
	if err != nil {
		return nil, false, fmt.Errorf("config: %w", err)
	}
	if cfg.API.AuthToken == "" {
		return nil, false, errors.New("api.auth_token is not set; the ohttp commands use the operator token")
	}
	value, err := boxAdminCall(cfg, method, path, nil)
	return value, *asJSON, err
}

func printOHTTPResult(out io.Writer, value map[string]any) {
	if value["enabled"] != true {
		fmt.Fprintln(out, "OHTTP gateway: off")
		return
	}
	fmt.Fprintln(out, "OHTTP gateway: on")
	fmt.Fprintf(out, "current key ID: %v\n", value["current_key_id"])
	if previous := value["previous_key_id"]; previous != nil {
		fmt.Fprintf(out, "previous key ID: %v\n", previous)
		fmt.Fprintf(out, "previous key grace ends: %v\n", value["grace_end"])
	}
}
