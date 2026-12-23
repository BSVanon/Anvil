package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
)

const pushUsage = "usage: anvil push list [-json] [-config path] | anvil push remove (-owner KEY -device ID | -orphans) [-json] [-config path]"

// cmdPush is the operator CLI for web push devices. It calls the node's
// operator routes (GET /admin/push, POST /admin/push/remove) and prints what
// they answer: the CLI and the admin API give the same results. It shows the
// endpoint's origin only, never an endpoint or a key.
func cmdPush(args []string) {
	value, asJSON, err := runPush(args)
	if err != nil {
		fatal("push: " + err.Error())
	}
	if asJSON {
		encoder := json.NewEncoder(os.Stdout)
		encoder.SetIndent("", "  ")
		_ = encoder.Encode(value)
		return
	}
	printPushResult(value)
}

func runPush(args []string) (map[string]any, bool, error) {
	if len(args) == 0 {
		return nil, false, errors.New(pushUsage)
	}
	sub := args[0]
	fs := flag.NewFlagSet("push "+sub, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	configPath := fs.String("config", defaultConfigPath(), "path to config file")
	asJSON := fs.Bool("json", false, "print JSON")
	owner := fs.String("owner", "", "owner identity key")
	device := fs.String("device", "", "device ID")
	orphans := fs.Bool("orphans", false, "remove every orphaned device")
	if err := fs.Parse(args[1:]); err != nil || len(fs.Args()) != 0 {
		return nil, false, errors.New(pushUsage)
	}
	cfg, err := loadOperatorConfigCLI(*configPath)
	if err != nil {
		return nil, false, fmt.Errorf("config: %w", err)
	}
	switch sub {
	case "list":
		if *owner != "" || *device != "" || *orphans {
			return nil, false, errors.New(pushUsage)
		}
		value, err := boxAdminCall(cfg, http.MethodGet, "/admin/push", nil)
		return value, *asJSON, err
	case "remove":
		one := *owner != "" || *device != ""
		if one == *orphans || (one && (*owner == "" || *device == "")) {
			return nil, false, errors.New("name one device with -owner and -device, or use -orphans")
		}
		body, _ := json.Marshal(map[string]any{"owner": *owner, "deviceId": *device, "orphans": *orphans})
		value, err := boxAdminCall(cfg, http.MethodPost, "/admin/push/remove", body)
		return value, *asJSON, err
	default:
		return nil, false, errors.New(pushUsage)
	}
}

func printPushResult(value map[string]any) {
	devices, ok := value["devices"].([]any)
	if !ok {
		fmt.Printf("removed %v\n", value["removed"])
		return
	}
	for _, raw := range devices {
		d, _ := raw.(map[string]any)
		scope, _ := d["scope"].(map[string]any)
		state := "live"
		if d["orphan"] == true {
			state = "orphan"
		}
		fmt.Printf("owner=%v device=%v scope=%v:%v origin=%v %s\n", d["owner"], d["deviceId"], scope["kind"], scope["name"], d["endpointOrigin"], state)
	}
	fmt.Printf("%v devices, %v orphaned\n", value["count"], value["orphans"])
}
