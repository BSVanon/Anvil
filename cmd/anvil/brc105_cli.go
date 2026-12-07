package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"

	"github.com/BSVanon/Anvil/internal/config"
)

const brc105Usage = "usage: anvil brc105 recovery list | delete <id> [-json] [-config path]"

// cmdBRC105 is the operator CLI for the BRC-105 recovery records, a payment
// the node accepted but has not yet inserted into earnings. The records live
// in the running node, so the commands call its operator routes (GET
// /admin/brc105/recovery, DELETE /admin/brc105/recovery/{id}) and print what
// they answer: the CLI and the admin API give the same results.
func cmdBRC105(args []string) {
	value, asJSON, err := runBRC105(args)
	if err != nil {
		fatal("brc105: " + err.Error())
	}
	if asJSON {
		encoder := json.NewEncoder(os.Stdout)
		encoder.SetIndent("", "  ")
		_ = encoder.Encode(value)
		return
	}
	printBRC105Result(os.Stdout, value)
}

func runBRC105(args []string) (map[string]any, bool, error) {
	if len(args) < 2 || args[0] != "recovery" {
		return nil, false, errors.New(brc105Usage)
	}
	sub := args[1]
	fs := flag.NewFlagSet("brc105 recovery "+sub, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	configPath := fs.String("config", defaultConfigPath(), "path to config file")
	asJSON := fs.Bool("json", false, "print JSON")
	method, path := http.MethodGet, "/admin/brc105/recovery"
	switch sub {
	case "list":
		if err := fs.Parse(args[2:]); err != nil || len(fs.Args()) != 0 {
			return nil, false, errors.New(brc105Usage)
		}
	case "delete":
		if len(args) < 3 {
			return nil, false, errors.New(brc105Usage)
		}
		if err := fs.Parse(args[3:]); err != nil || len(fs.Args()) != 0 {
			return nil, false, errors.New(brc105Usage)
		}
		method, path = http.MethodDelete, path+"/"+url.PathEscape(args[2])
	default:
		return nil, false, errors.New(brc105Usage)
	}
	cfg, err := config.Load(*configPath)
	if err != nil {
		return nil, false, fmt.Errorf("config: %w", err)
	}
	value, err := boxAdminCall(cfg, method, path, nil)
	return value, *asJSON, err
}

// printBRC105Result prints a listing or a delete answer for a person: ids,
// transaction ids and states only.
func printBRC105Result(out io.Writer, value map[string]any) {
	if items, ok := value["records"].([]any); ok {
		for _, raw := range items {
			item, _ := raw.(map[string]any)
			state := "waiting"
			if item["live"] == true {
				state = "in progress"
			} else if item["readable"] != true {
				state = "unreadable"
			}
			fmt.Fprintf(out, "%v tx %v output %d %s\n", item["id"], item["txid"], channelCount(item["outputIndex"]), state)
		}
		fmt.Fprintf(out, "%d records\n", channelCount(value["total"]))
		return
	}
	if value["deleted"] == true {
		fmt.Fprintf(out, "deleted %v\n", value["id"])
	}
}
