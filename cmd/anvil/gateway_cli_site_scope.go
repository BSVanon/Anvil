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
	"strings"
	"time"

	"github.com/BSVanon/Anvil/internal/config"
	"github.com/BSVanon/Anvil/internal/sitesfile"
)

const gatewaySiteScopeUsage = "usage: anvil gateway site scope <entry> [--json] [--all] [--config path]"
const maxGatewaySiteScopeRetries = 12
const maxGatewaySiteScopePageLimit = 10000

var gatewaySiteScopeRetryWait = time.Sleep

func cmdGatewaySiteScope(args []string) {
	result, raw, asJSON, err := runGatewaySiteScope(args)
	if err != nil {
		fatal("gateway site scope: " + err.Error())
	}
	if asJSON {
		if raw != nil {
			_, _ = os.Stdout.Write(raw)
			return
		}
		encoder := json.NewEncoder(os.Stdout)
		encoder.SetIndent("", "  ")
		_ = encoder.Encode(result)
		return
	}
	printGatewaySiteScope(os.Stdout, result)
}

func runGatewaySiteScope(args []string) (map[string]any, []byte, bool, error) {
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		args = append(append([]string(nil), args[1:]...), args[0])
	}
	fs := flag.NewFlagSet("gateway site scope", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	configPath := fs.String("config", defaultConfigPath(), "path to config file")
	asJSON := fs.Bool("json", false, "print route JSON")
	all := fs.Bool("all", false, "read every scope page")
	if err := fs.Parse(args); err != nil || len(fs.Args()) != 1 {
		return nil, nil, false, errors.New(gatewaySiteScopeUsage)
	}
	entry, err := sitesfile.ParseEntry(fs.Args()[0])
	if err != nil {
		return nil, nil, false, errors.New("invalid site entry")
	}
	cfg, err := loadConfigCLI(*configPath)
	if err != nil {
		return nil, nil, false, fmt.Errorf("config: %w", err)
	}
	if cfg.API.AuthToken == "" {
		return nil, nil, false, errors.New("api.auth_token is not set; the scope command uses the operator token")
	}
	path := "/admin/sites/" + url.PathEscape(entry.Value) + "/scope"
	if *all {
		path += "?limit=" + strconv.Itoa(maxGatewaySiteScopePageLimit)
	}
	result, raw, err := gatewaySiteScopeCall(cfg, path)
	if err != nil {
		return nil, nil, false, err
	}
	if !*all {
		return result, raw, *asJSON, nil
	}
	if err := gatewaySiteScopeAll(cfg, path, result); err != nil {
		return nil, nil, false, err
	}
	return result, nil, *asJSON, nil
}

func gatewaySiteScopeAll(cfg *config.Config, path string, result map[string]any) error {
	scope, ok := result["scope"].(map[string]any)
	if !ok {
		return errors.New("scope route returned an invalid response")
	}
	all, _ := scope["outpoints"].([]any)
	separator := "?"
	if strings.Contains(path, "?") {
		separator = "&"
	}
	for {
		next, _ := scope["next"].(string)
		if next == "" {
			scope["outpoints"] = all
			return nil
		}
		page, _, err := gatewaySiteScopeCall(cfg, path+separator+"after="+url.QueryEscape(next))
		if err != nil {
			return err
		}
		nextScope, ok := page["scope"].(map[string]any)
		if !ok {
			return errors.New("scope route returned an invalid response")
		}
		items, ok := nextScope["outpoints"].([]any)
		if !ok {
			return errors.New("scope route returned an invalid response")
		}
		all = append(all, items...)
		scope["next"], _ = nextScope["next"].(string)
	}
}

func gatewaySiteScopeCall(cfg *config.Config, path string) (map[string]any, []byte, error) {
	for attempt := 0; attempt <= maxGatewaySiteScopeRetries; attempt++ {
		value, raw, retryAfter, err := gatewaySiteScopeRequest(cfg, path)
		if retryAfter == 0 {
			return value, raw, err
		}
		if attempt == maxGatewaySiteScopeRetries {
			return nil, nil, errors.New("scope scan is still running after 12 retries")
		}
		gatewaySiteScopeRetryWait(retryAfter)
	}
	return nil, nil, errors.New("scope scan retries exhausted")
}

func gatewaySiteScopeRequest(cfg *config.Config, path string) (map[string]any, []byte, time.Duration, error) {
	value, raw, status, header, err := gatewaySiteReadRequest(cfg, path)
	if err != nil {
		return nil, nil, 0, err
	}
	if status == http.StatusServiceUnavailable && value["code"] == "scope_scanning" {
		seconds, err := strconv.Atoi(header.Get("Retry-After"))
		if err != nil || seconds <= 0 || seconds > 60 {
			seconds = 5
		}
		return nil, nil, time.Duration(seconds) * time.Second, nil
	}
	if err := gatewaySiteReadError(path, status, value); err != nil {
		return nil, nil, 0, err
	}
	return value, raw, 0, nil
}

func gatewaySiteReadRequest(cfg *config.Config, path string) (map[string]any, []byte, int, http.Header, error) {
	endpoint := fmt.Sprintf("http://127.0.0.1%s%s", normalizePort(cfg.Node.APIListen), path)
	request, err := http.NewRequest(http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, nil, 0, nil, err
	}
	request.Header.Set("Authorization", "Bearer "+cfg.API.AuthToken)
	rememberOperatorNode(cfg)
	response, err := operatorLoopbackHTTP(25 * time.Second).Do(request)
	if err != nil {
		if refusal := listenerRefusal(err); refusal != nil {
			return nil, nil, 0, nil, refusal
		}
		return nil, nil, 0, nil, errors.New("the node did not answer; is it running?")
	}
	defer response.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(response.Body, 64<<20))
	if err != nil {
		return nil, nil, 0, nil, err
	}
	var value map[string]any
	if err := json.Unmarshal(raw, &value); err != nil {
		return nil, nil, 0, nil, fmt.Errorf("GET %s answered %d without JSON", path, response.StatusCode)
	}
	return value, raw, response.StatusCode, response.Header, nil
}

func gatewaySiteReadError(path string, status int, value map[string]any) error {
	if status != http.StatusOK {
		message, _ := value["error"].(string)
		if code, _ := value["code"].(string); code != "" {
			message = code + ": " + message
		}
		return fmt.Errorf("GET %s answered %d: %s", path, status, message)
	}
	return nil
}

func printGatewaySiteScope(out io.Writer, result map[string]any) {
	scope, _ := result["scope"].(map[string]any)
	limits, _ := result["limits"].(map[string]any)
	versions, _ := result["versions"].([]any)
	truncated, _ := scope["truncated_by"].([]any)
	fmt.Fprintf(out, "origin %v latest %v versions %d\n", result["origin"], result["latest"], len(versions))
	fmt.Fprintf(out, "scope %v truncated_by %v total %v\n", scope["state"], truncated, scope["total"])
	fmt.Fprintf(out, "limits depth %v outpoints %v bytes %v source %v\n", limits["max_depth"], limits["max_outpoints"], limits["max_bytes"], limits["source"])
	if siteMap, _ := result["site_map"].(map[string]any); siteMap != nil {
		reason, _ := siteMap["error"].(string)
		switch {
		case siteMap["present"] == true:
			fmt.Fprintf(out, "site map valid %v entries %v", siteMap["valid"], siteMap["entries"])
			if reason != "" {
				fmt.Fprintf(out, " error %s", reason)
			}
			fmt.Fprintln(out)
		case reason != "":
			fmt.Fprintf(out, "site map not checked: %s\n", reason)
		}
	}
}
