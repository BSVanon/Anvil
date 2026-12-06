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
	"strconv"

	"github.com/BSVanon/Anvil/internal/config"
)

const channelsUsage = "usage: anvil channels list [-after <channelId>] [-limit N] | show <channelId> | close <channelId> | return <channelId> [-json] [-config path]"

// channelsReturnHelp is the `return` help text (CH2-C5): the mark is for ever
// in this release, and the operator's close still works on a marked channel.
const channelsReturnHelp = "anvil channels return <channelId> marks an active channel so the payer's returnSig is honoured even after updates.\n" +
	"The mark is irreversible in this release (no unmark): the scheduler does not close a marked channel at its due height.\n" +
	"anvil channels close <channelId> still closes a marked channel at the latest accepted split now."

// channelsReturnNote is printed under a marked channel's text view.
const channelsReturnNote = "  return mark is irreversible in this release; anvil channels close <channelId> still closes at the latest accepted split"

// cmdChannels is the operator CLI for payment channels (CH2-F). The records
// live in the running node, so the commands call its operator routes (GET
// /admin/channels, GET /admin/channels/{id}, POST .../close, POST .../return)
// and print what they answer: the CLI and the admin API give the same results.
func cmdChannels(args []string) {
	value, asJSON, err := runChannels(args)
	if err != nil {
		fatal("channels: " + err.Error())
	}
	if asJSON {
		encoder := json.NewEncoder(os.Stdout)
		encoder.SetIndent("", "  ")
		_ = encoder.Encode(value)
		return
	}
	printChannelsResult(os.Stdout, value)
}

func runChannels(args []string) (map[string]any, bool, error) {
	if len(args) == 0 {
		return nil, false, errors.New(channelsUsage)
	}
	sub := args[0]
	fs := flag.NewFlagSet("channels "+sub, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	configPath := fs.String("config", defaultConfigPath(), "path to config file")
	asJSON := fs.Bool("json", false, "print JSON")
	after := fs.String("after", "", "list channels after this channelId")
	limit := fs.Int("limit", 0, "page size (default 100, at most 500)")
	method, path := http.MethodGet, ""
	switch sub {
	case "list":
		if err := fs.Parse(args[1:]); err != nil || len(fs.Args()) != 0 {
			return nil, false, errors.New(channelsUsage)
		}
		query := url.Values{}
		if *after != "" {
			query.Set("after", *after)
		}
		if *limit > 0 {
			query.Set("limit", strconv.Itoa(*limit))
		}
		path = "/admin/channels"
		if len(query) > 0 {
			path += "?" + query.Encode()
		}
	case "show", "close", "return":
		if len(args) < 2 {
			if sub == "return" {
				return nil, false, errors.New(channelsUsage + "\n" + channelsReturnHelp)
			}
			return nil, false, errors.New(channelsUsage)
		}
		if err := fs.Parse(args[2:]); err != nil || len(fs.Args()) != 0 {
			return nil, false, errors.New(channelsUsage)
		}
		path = "/admin/channels/" + url.PathEscape(args[1])
		if sub != "show" {
			method, path = http.MethodPost, path+"/"+sub
		}
	default:
		return nil, false, errors.New(channelsUsage)
	}
	cfg, err := config.Load(*configPath)
	if err != nil {
		return nil, false, fmt.Errorf("config: %w", err)
	}
	if cfg.API.AuthToken == "" {
		return nil, false, errors.New("api.auth_token is not set; the channels commands use the operator token")
	}
	value, err := boxAdminCall(cfg, method, path, nil)
	return value, *asJSON, err
}

// printChannelsResult prints a page, one channel, or a close answer for a
// person. It names channels, states and amounts; never a key or signature.
func printChannelsResult(out io.Writer, value map[string]any) {
	if items, ok := value["channels"].([]any); ok {
		for _, raw := range items {
			item, _ := raw.(map[string]any)
			fmt.Fprintln(out, channelLine(item))
		}
		total := channelCount(value["total"])
		switch {
		case total == 1:
			fmt.Fprintln(out, "1 channel")
		default:
			fmt.Fprintf(out, "%d channels\n", total)
		}
		if next, _ := value["next"].(string); next != "" {
			fmt.Fprintf(out, "(more follow; continue with -after %s)\n", next)
		}
		return
	}
	if txid, ok := value["txid"].(string); ok {
		fmt.Fprintf(out, "%v %v close %s\n", value["channelId"], value["state"], txid)
		return
	}
	fmt.Fprintln(out, channelLine(value))
	if value["returnMarked"] == true {
		fmt.Fprintln(out, channelsReturnNote)
	}
	fmt.Fprintf(out, "  payer identity %v\n", value["payerIdentityKey"])
	fmt.Fprintf(out, "  deposit %v:%v refund lock %v close due %v\n", value["depositTxid"], channelCount(value["depositVout"]), channelCount(value["refundLockTime"]), channelCount(value["closeDueHeight"]))
	if closeTxid, _ := value["closeTxid"].(string); closeTxid != "" {
		fmt.Fprintf(out, "  close %s broadcast at %v earnings inserted %v\n", closeTxid, channelCount(value["closeBroadcastHeight"]), value["earningsInserted"] == true)
	}
	if value["writeUncertain"] == true {
		fmt.Fprintln(out, "  record write uncertain: unavailable until restart")
	}
}

func channelLine(item map[string]any) string {
	line := fmt.Sprintf("%v %v deposit %d paid %d (seq %d)", item["channelId"], item["state"],
		channelCount(item["depositValue"]), channelCount(item["lastAmount"]), channelCount(item["lastSeq"]))
	if item["returnMarked"] == true {
		line += " return-marked"
	}
	return line
}

func channelCount(raw any) int64 {
	switch n := raw.(type) {
	case float64:
		return int64(n)
	case int64:
		return n
	case int:
		return int64(n)
	}
	return 0
}
