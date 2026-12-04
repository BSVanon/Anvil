package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/BSVanon/Anvil/internal/config"
)

const boxUsage = "usage: anvil box list [-json] [-config path] | anvil box suspend|resume (-box ID | -owner KEY) [-json] [-config path]"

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
	if err := fs.Parse(args[1:]); err != nil || len(fs.Args()) != 0 {
		return nil, false, errors.New(boxUsage)
	}
	cfg, err := config.Load(*configPath)
	if err != nil {
		return nil, false, fmt.Errorf("config: %w", err)
	}
	switch sub {
	case "list":
		if *box != "" || *owner != "" {
			return nil, false, errors.New(boxUsage)
		}
		value, err := boxAdminCall(cfg, http.MethodGet, "/admin/boxes", nil)
		return value, *asJSON, err
	case "suspend", "resume":
		if (*box == "") == (*owner == "") {
			return nil, false, errors.New("name exactly one of -box or -owner")
		}
		body, _ := json.Marshal(map[string]string{"box": *box, "owner": *owner})
		value, err := boxAdminCall(cfg, http.MethodPost, "/admin/boxes/"+sub, body)
		return value, *asJSON, err
	default:
		return nil, false, errors.New(boxUsage)
	}
}

// boxAdminCall makes one operator request to the local node.
func boxAdminCall(cfg *config.Config, method, path string, body []byte) (map[string]any, error) {
	if cfg.API.AuthToken == "" {
		return nil, errors.New("api.auth_token is not set; the box commands use the operator token")
	}
	url := fmt.Sprintf("http://127.0.0.1%s%s", normalizePort(cfg.Node.APIListen), path)
	request, err := http.NewRequest(method, url, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	request.Header.Set("Authorization", "Bearer "+cfg.API.AuthToken)
	if body != nil {
		request.Header.Set("Content-Type", "application/json")
	}
	response, err := loopbackHTTP(10 * time.Second).Do(request)
	if err != nil {
		return nil, errors.New("the node did not answer; is it running?")
	}
	defer response.Body.Close()
	var value map[string]any
	if err := json.NewDecoder(io.LimitReader(response.Body, 64<<20)).Decode(&value); err != nil {
		return nil, fmt.Errorf("%s %s answered %d without JSON", method, path, response.StatusCode)
	}
	if response.StatusCode != http.StatusOK {
		message, _ := value["error"].(string)
		if code, _ := value["code"].(string); code != "" {
			message = code + ": " + message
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
		return
	}
	verb := "resumed"
	if value["suspended"] == true {
		verb = "suspended"
	}
	if box, _ := value["box"].(string); box != "" {
		fmt.Printf("box %s %s\n", box, verb)
		return
	}
	fmt.Printf("owner %v %s\n", value["owner"], verb)
}
