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
	"time"
)

// alertsCallTimeout is the CLI's wait for POST /admin/alerts/test. The route's
// worst case is the webhook (10 s), the ping (30 s), the fail request (30 s)
// and the trailing ping after it (30 s), one after another; the margin keeps
// a receiver that hangs reported as "failed (timeout)" by the node, never as a
// node that did not answer.
const alertsCallTimeout = 150 * time.Second

const alertsUsage = "usage: anvil alerts test [-target webhook|ping|fail]... [-json] [-config path]"

// alertTargetFlag collects -target values, repeated or comma separated.
type alertTargetFlag []string

func (f *alertTargetFlag) String() string { return strings.Join(*f, ",") }

func (f *alertTargetFlag) Set(value string) error {
	for _, name := range strings.Split(value, ",") {
		if name = strings.TrimSpace(name); name != "" {
			*f = append(*f, name)
		}
	}
	return nil
}

// cmdAlerts is the operator CLI for notification targets. `anvil alerts test`
// calls POST /admin/alerts/test and prints what it answers, one line per
// target. It exits 1 if any target failed or the node refused the test. No
// line names a URL.
func cmdAlerts(args []string) {
	value, asJSON, err := runAlerts(args)
	if err != nil {
		fatal("alerts: " + err.Error())
		return
	}
	if asJSON {
		encoder := json.NewEncoder(os.Stdout)
		encoder.SetIndent("", "  ")
		_ = encoder.Encode(value)
	}
	if failed := printAlertsResult(value, asJSON); failed {
		commandExit(1)
	}
}

func runAlerts(args []string) (map[string]any, bool, error) {
	if len(args) == 0 || args[0] != "test" {
		return nil, false, errors.New(alertsUsage)
	}
	fs := flag.NewFlagSet("alerts test", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	configPath := fs.String("config", defaultConfigPath(), "path to config file")
	asJSON := fs.Bool("json", false, "print JSON")
	var targets alertTargetFlag
	fs.Var(&targets, "target", "target to test: webhook, ping or fail (repeatable or comma separated); default every configured target except fail")
	if err := fs.Parse(args[1:]); err != nil || len(fs.Args()) != 0 {
		return nil, false, errors.New(alertsUsage)
	}
	cfg, err := loadOperatorConfigCLI(*configPath)
	if err != nil {
		return nil, false, fmt.Errorf("config: %w", err)
	}
	var body []byte
	if len(targets) > 0 {
		body, _ = json.Marshal(map[string]any{"targets": []string(targets)})
	}
	value, err := boxAdminCallTimeout(cfg, alertsCallTimeout, http.MethodPost, "/admin/alerts/test", body)
	return value, *asJSON, err
}

// printAlertsResult prints one line per target (unless asJSON, which printed
// the answer) and reports whether any target failed.
func printAlertsResult(value map[string]any, asJSON bool) bool {
	results, _ := value["results"].([]any)
	failed := false
	for _, raw := range results {
		result, _ := raw.(map[string]any)
		target, _ := result["target"].(string)
		if sent, _ := result["sent"].(bool); sent {
			if !asJSON {
				fmt.Printf("%s: sent\n", target)
			}
			continue
		}
		failed = true
		if !asJSON {
			fmt.Printf("%s: failed (%v)\n", target, result["error"])
		}
	}
	return failed
}
