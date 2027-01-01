package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/BSVanon/Anvil/internal/config"
)

const boxUsage = "usage: anvil box list [-json] [-config path] | anvil box info -pool ID [-json] [-config path] | anvil box suspend|resume (-box ID | -owner KEY | -pool ID) [-json] [-config path]"

// cmdBox is the operator CLI for capability boxes. The box store is the
// running node's open database, so the commands call the node's operator
// routes (GET /admin/boxes, POST /admin/boxes/suspend|resume) and print what
// they answer: the CLI and the admin API give the same results. Neither
// reads a message.
func cmdBox(args []string) {
	value, asJSON, err := runBox(args)
	if err != nil {
		fatal("box: " + err.Error())
	}
	if asJSON {
		encoder := json.NewEncoder(os.Stdout)
		encoder.SetIndent("", "  ")
		_ = encoder.Encode(value)
		return
	}
	printBoxResult(value)
}

func runBox(args []string) (map[string]any, bool, error) {
	if len(args) == 0 {
		return nil, false, errors.New(boxUsage)
	}
	sub := args[0]
	fs := flag.NewFlagSet("box "+sub, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	configPath := fs.String("config", defaultConfigPath(), "path to config file")
	asJSON := fs.Bool("json", false, "print JSON")
	box := fs.String("box", "", "box ID")
	owner := fs.String("owner", "", "owner identity key")
	pool := fs.String("pool", "", "claim pool ID")
	if err := fs.Parse(args[1:]); err != nil || len(fs.Args()) != 0 {
		return nil, false, errors.New(boxUsage)
	}
	cfg, err := loadOperatorConfigCLI(*configPath)
	if err != nil {
		return nil, false, fmt.Errorf("config: %w", err)
	}
	switch sub {
	case "list":
		if *box != "" || *owner != "" || *pool != "" {
			return nil, false, errors.New(boxUsage)
		}
		value, err := boxAdminCall(cfg, http.MethodGet, "/admin/boxes", nil)
		return value, *asJSON, err
	case "info":
		if *pool == "" || *box != "" || *owner != "" {
			return nil, false, errors.New(boxUsage)
		}
		value, err := boxAdminCall(cfg, http.MethodGet, "/admin/boxes?pool="+url.QueryEscape(*pool), nil)
		return value, *asJSON, err
	case "suspend", "resume":
		named := 0
		for _, v := range []string{*box, *owner, *pool} {
			if v != "" {
				named++
			}
		}
		if named != 1 {
			return nil, false, errors.New("name exactly one of -box, -owner or -pool")
		}
		body, _ := json.Marshal(map[string]string{"box": *box, "owner": *owner, "pool": *pool})
		value, err := boxAdminCall(cfg, http.MethodPost, "/admin/boxes/"+sub, body)
		return value, *asJSON, err
	default:
		return nil, false, errors.New(boxUsage)
	}
}

// boxAdminCall makes one operator request to the local node.
func boxAdminCall(cfg *config.Config, method, path string, body []byte) (map[string]any, error) {
	return boxAdminCallTimeout(cfg, 10*time.Second, method, path, body)
}

// boxAdminCallTimeout is boxAdminCall with the client's overall timeout set by
// the caller, for the one command whose route can run longer than 10 seconds.
func boxAdminCallTimeout(cfg *config.Config, timeout time.Duration, method, path string, body []byte) (map[string]any, error) {
	response, err := boxAdminResponse(cfg, timeout, method, path, body)
	if err != nil {
		return nil, err
	}
	defer response.Body.Close()
	return decodeOperatorCLIResponse(response, method, path, false)
}

func boxAdminResponse(cfg *config.Config, timeout time.Duration, method, path string, body []byte) (*http.Response, error) {
	if cfg.API.AuthToken == "" {
		return nil, errors.New("api.auth_token is not set; the box commands use the operator token")
	}
	origin := "http://127.0.0.1" + normalizePort(cfg.Node.APIListen)
	rememberOperatorNode(cfg)
	return operatorCLIResponse(operatorLoopbackHTTP(timeout), cfg.API.AuthToken, method, origin, path, body)
}

func operatorCLIRequest(client *http.Client, token, method, origin, path string, body []byte, acceptPending bool) (map[string]any, error) {
	response, err := operatorCLIResponse(client, token, method, origin, path, body)
	if err != nil {
		return nil, err
	}
	defer response.Body.Close()
	return decodeOperatorCLIResponse(response, method, path, acceptPending)
}

func operatorCLIResponse(client *http.Client, token, method, origin, path string, body []byte) (*http.Response, error) {
	request, err := http.NewRequest(method, origin+path, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	request.Header.Set("Authorization", "Bearer "+token)
	if body != nil {
		request.Header.Set("Content-Type", "application/json")
	}
	response, err := client.Do(request)
	if err != nil {
		if refusal := listenerRefusal(err); refusal != nil {
			return nil, refusal
		}
		return nil, errors.New("the node did not answer; is it running?")
	}
	return response, nil
}

func decodeOperatorCLIResponse(response *http.Response, method, path string, acceptPending bool) (map[string]any, error) {
	var value map[string]any
	if err := json.NewDecoder(io.LimitReader(response.Body, 64<<20)).Decode(&value); err != nil {
		return nil, fmt.Errorf("%s %s answered %d without JSON", method, path, response.StatusCode)
	}
	if response.StatusCode != http.StatusOK && !(acceptPending && response.StatusCode == http.StatusAccepted) {
		message, _ := value["error"].(string)
		if code, _ := value["code"].(string); code != "" {
			message = code + ": " + message
		}
		if wait := strings.TrimSpace(response.Header.Get("Retry-After")); response.StatusCode == http.StatusTooManyRequests && wait != "" {
			message += " (retry after " + wait + " s)"
		}
		return nil, fmt.Errorf("%s %s answered %d: %s", method, path, response.StatusCode, message)
	}
	return value, nil
}

func printBoxResult(value map[string]any) {
	if boxes, ok := value["boxes"].([]any); ok {
		for _, raw := range boxes {
			b, _ := raw.(map[string]any)
			state := "live"
			switch {
			case b["revoked"] == true:
				state = "revoked"
			case b["expired"] == true:
				state = "expired"
			}
			flags := []string{state}
			if b["suspended"] == true {
				flags = append(flags, "suspended")
			}
			if b["owner_suspended"] == true {
				flags = append(flags, "owner-suspended")
			}
			fmt.Printf("%v %v owner=%v mode=%v %s\n", b["kind"], b["id"], b["owner"], b["mode"], strings.Join(flags, ","))
		}
		owners, _ := value["suspended_owners"].([]any)
		for _, owner := range owners {
			fmt.Printf("suspended owner %v\n", owner)
		}
		if len(boxes) == 0 && len(owners) == 0 {
			fmt.Println("no boxes")
		}
		if totals, ok := value["pool_bytes"].(map[string]any); ok {
			fmt.Printf("pool bytes %.0f of %.0f (per owner cap %.0f)\n", totals["bytes"], totals["cap"], totals["owner_cap"])
		}
		return
	}
	if pool, ok := value["pool"].(map[string]any); ok {
		fmt.Printf("pool %v owner=%v items=%v bytes=%v fallback=%v suspended=%v owner-suspended=%v\n",
			pool["id"], pool["owner"], pool["items"], pool["bytes"], pool["has_fallback"], pool["suspended"], pool["owner_suspended"])
		return
	}
	verb := "resumed"
	if value["suspended"] == true {
		verb = "suspended"
	}
	if pool, _ := value["pool"].(string); pool != "" {
		fmt.Printf("pool %s %s\n", pool, verb)
		return
	}
	if box, _ := value["box"].(string); box != "" {
		fmt.Printf("box %s %s\n", box, verb)
		return
	}
	fmt.Printf("owner %v %s\n", value["owner"], verb)
}
