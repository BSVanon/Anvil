package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"

	"github.com/BSVanon/Anvil/internal/sidecar"
)

const sidecarUsage = `usage: anvil sidecar list|add <file>|set <name> <file>|remove <name>|status [name]|secret <name>|rotate-secret <name> [--json] [--config path]
Add and set read a registry entry as JSON. Secret commands access the local data directory.`

func cmdSidecar(args []string) {
	if len(args) == 1 && (args[0] == "--help" || args[0] == "-h") {
		fmt.Println(sidecarUsage)
		return
	}
	value, asJSON, err := runSidecar(args)
	if err != nil {
		fatal("sidecar: " + err.Error())
	}
	if asJSON {
		encoder := json.NewEncoder(os.Stdout)
		encoder.SetIndent("", "  ")
		_ = encoder.Encode(value)
		return
	}
	switch {
	case value["status"] == "repair_pending":
		fmt.Printf("%s %s (committed, repair pending)\n", args[0], value["name"])
	case value["secret"] != nil:
		fmt.Println(value["secret"])
	case value["sidecars"] != nil:
		items, _ := value["sidecars"].([]any)
		for _, item := range items {
			entry, _ := item.(map[string]any)
			fmt.Printf("%s %s\n", entry["name"], entry["health"])
		}
	default:
		fmt.Printf("%s %s\n", args[0], value["name"])
	}
}

func runSidecar(args []string) (map[string]any, bool, error) {
	usage := errors.New(sidecarUsage)
	if len(args) == 0 {
		return nil, false, usage
	}
	sub := args[0]
	positional := map[string]int{"list": 0, "add": 1, "set": 2, "remove": 1, "status": 0, "secret": 1, "rotate-secret": 1}
	want, ok := positional[sub]
	if !ok {
		return nil, false, usage
	}
	fs := flag.NewFlagSet("sidecar "+sub, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	configPath := fs.String("config", defaultConfigPath(), "path to config file")
	asJSON := fs.Bool("json", false, "print JSON")
	if err := fs.Parse(args[1:]); err != nil {
		return nil, false, usage
	}
	args = fs.Args()
	if sub == "status" && len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		want = 1
	}
	if len(args) < want || fs.Parse(args[want:]) != nil || len(fs.Args()) != 0 {
		return nil, false, usage
	}
	var name string
	if want > 0 && sub != "add" {
		name = args[0]
		if !sidecar.ValidName(name) {
			return nil, false, errors.New("invalid sidecar name")
		}
	}
	if sub == "secret" || sub == "rotate-secret" {
		cfg, err := loadTxFolderConfig(*configPath)
		if err != nil {
			return nil, false, err
		}
		secret, err := sidecar.LocalSecret(cfg.Node.DataDir, name, sub == "rotate-secret")
		return map[string]any{"name": name, "secret": secret}, *asJSON, err
	}
	cfg, err := loadOperatorConfigCLI(*configPath)
	if err != nil {
		return nil, false, err
	}
	if cfg.API.AuthToken == "" {
		return nil, false, errors.New("api.auth_token is not set")
	}
	method, path := http.MethodGet, "/admin/sidecars"
	var body []byte
	switch sub {
	case "add", "set":
		body, err = readSidecarInput(args[want-1])
		if err != nil {
			return nil, false, err
		}
		method = http.MethodPost
		if sub == "set" {
			method, path = http.MethodPut, path+"/"+name
		}
	case "remove":
		method, path = http.MethodDelete, path+"/"+name
	}
	value, err := sidecarAdminCall(cfg, method, path, body)
	if err != nil || sub != "status" || name == "" {
		return value, *asJSON, err
	}
	items, _ := value["sidecars"].([]any)
	for _, item := range items {
		entry, _ := item.(map[string]any)
		if entry["name"] == name {
			return map[string]any{"sidecars": []any{entry}}, *asJSON, nil
		}
	}
	return nil, *asJSON, errors.New("sidecar name not configured")
}
