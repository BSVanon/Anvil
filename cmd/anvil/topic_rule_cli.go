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

const topicRuleUsage = "usage: anvil topic-rule list | set <topic> <signer-pubkey-hex> | clear <topic> [-json] [-config path]"

// cmdTopicRule is the operator CLI for who may set a /data topic's payment or
// token rule. The pins live in the running node's envelope store, so the
// commands call its operator routes (GET, PUT and DELETE /admin/topic-rules)
// and print what they answer: the CLI and the admin API give the same results.
func cmdTopicRule(args []string) {
	value, asJSON, err := runTopicRule(args)
	if err != nil {
		fatal("topic-rule: " + err.Error())
	}
	if asJSON {
		encoder := json.NewEncoder(os.Stdout)
		encoder.SetIndent("", "  ")
		_ = encoder.Encode(value)
		return
	}
	printTopicRuleResult(os.Stdout, value)
}

func runTopicRule(args []string) (map[string]any, bool, error) {
	if len(args) == 0 {
		return nil, false, errors.New(topicRuleUsage)
	}
	sub := args[0]
	positional := map[string]int{"list": 0, "set": 2, "clear": 1}
	want, ok := positional[sub]
	if !ok || len(args) < 1+want {
		return nil, false, errors.New(topicRuleUsage)
	}
	fs := flag.NewFlagSet("topic-rule "+sub, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	configPath := fs.String("config", defaultConfigPath(), "path to config file")
	asJSON := fs.Bool("json", false, "print JSON")
	if err := fs.Parse(args[1+want:]); err != nil || len(fs.Args()) != 0 {
		return nil, false, errors.New(topicRuleUsage)
	}
	cfg, err := config.Load(*configPath)
	if err != nil {
		return nil, false, fmt.Errorf("config: %w", err)
	}
	var value map[string]any
	switch sub {
	case "list":
		value, err = boxAdminCall(cfg, http.MethodGet, "/admin/topic-rules", nil)
	case "set":
		body, _ := json.Marshal(map[string]string{"topic": args[1], "signer": args[2]})
		value, err = boxAdminCall(cfg, http.MethodPut, "/admin/topic-rules", body)
	default:
		value, err = boxAdminCall(cfg, http.MethodDelete, "/admin/topic-rules?topic="+url.QueryEscape(args[1]), nil)
	}
	return value, *asJSON, err
}

// printTopicRuleResult prints a listing, a set or a clear for a person.
func printTopicRuleResult(out io.Writer, value map[string]any) {
	line := func(r map[string]any) {
		declared := ""
		if r["declared"] == true {
			declared = " declared"
		}
		if r["expires_at_ms"] != nil {
			declared += fmt.Sprintf(" expires_at_ms=%.0f", r["expires_at_ms"])
		}
		if r["model"] == nil {
			fmt.Fprintf(out, "%q signer=%v source=%v no rule yet%s\n", fmt.Sprint(r["topic"]), r["signer"], r["source"], declared)
			return
		}
		price := ""
		if r["price_sats"] != nil {
			price = fmt.Sprintf(" price=%v", r["price_sats"])
		}
		fmt.Fprintf(out, "%q signer=%v source=%v model=%v%s%s\n", fmt.Sprint(r["topic"]), r["signer"], r["source"], r["model"], price, declared)
	}
	switch {
	case value["rules"] != nil:
		rules, _ := value["rules"].([]any)
		for _, raw := range rules {
			r, _ := raw.(map[string]any)
			line(r)
		}
		fmt.Fprintf(out, "%v rules\n", value["total"])
	case value["rule"] != nil:
		r, _ := value["rule"].(map[string]any)
		line(r)
	default:
		if value["cleared"] == true {
			fmt.Fprintln(out, "cleared")
			if value["declared"] == true {
				fmt.Fprintln(out, "the config declares this topic; the next start applies it again")
			}
		} else {
			fmt.Fprintln(out, "no rule was pinned")
		}
	}
}
