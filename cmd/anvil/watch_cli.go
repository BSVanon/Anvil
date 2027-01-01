package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"time"

	"github.com/BSVanon/Anvil/internal/config"
)

const watchUsage = "usage: anvil watch status [--json] [-config path] | anvil watch ack <name> <outpoint> [-config path]"

func cmdWatch(args []string) {
	if err := runWatch(args, os.Stdout); err != nil {
		fatal("watch: " + err.Error())
	}
}

func runWatch(args []string, output io.Writer) error {
	if len(args) == 0 {
		return errors.New(watchUsage)
	}
	fs := flag.NewFlagSet("watch "+args[0], flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	configPath := fs.String("config", defaultConfigPath(), "path to config file")
	switch args[0] {
	case "status":
		asJSON := fs.Bool("json", false, "print JSON")
		if err := fs.Parse(args[1:]); err != nil || fs.NArg() != 0 {
			return errors.New(watchUsage)
		}
		cfg, err := loadOperatorConfigCLI(*configPath)
		if err != nil {
			return fmt.Errorf("config: %w", err)
		}
		return watchStatus(output, cfg, *asJSON)
	case "ack":
		if len(args) < 3 || fs.Parse(args[3:]) != nil || fs.NArg() != 0 {
			return errors.New(watchUsage)
		}
		cfg, err := loadOperatorConfigCLI(*configPath)
		if err != nil {
			return fmt.Errorf("config: %w", err)
		}
		body, _ := json.Marshal(map[string]string{"name": args[1], "outpoint": args[2]})
		result, err := boxAdminCall(cfg, http.MethodPost, "/admin/watch/ack", body)
		if err != nil {
			return err
		}
		_, err = fmt.Fprintf(output, "acked=%t durable=%t already=%t\n",
			result["acked"] == true, result["durable"] == true, result["already"] == true)
		return err
	default:
		return errors.New(watchUsage)
	}
}

func watchStatus(output io.Writer, cfg *config.Config, asJSON bool) error {
	const path = "/admin/watch"
	response, err := boxAdminResponse(cfg, 10*time.Second, http.MethodGet, path, nil)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		_, err := decodeOperatorCLIResponse(response, http.MethodGet, path, false)
		return err
	}
	const maxResponse = 64 << 20
	raw, err := io.ReadAll(io.LimitReader(response.Body, maxResponse+1))
	if err != nil {
		return err
	}
	if len(raw) > maxResponse {
		return errors.New("watch status response is too large")
	}
	if asJSON {
		_, err := output.Write(raw)
		return err
	}
	var status struct {
		Sites []struct {
			Name, State, Latest, Acked, Code string
			Unacked                          []string
			Complete                         bool
		}
	}
	if err := json.Unmarshal(raw, &status); err != nil {
		return errors.New("invalid watch status response")
	}
	for _, site := range status.Sites {
		if _, err := fmt.Fprintf(output, "%s state=%s latest=%s acked=%s unacked=%d complete=%t code=%s\n",
			site.Name, site.State, site.Latest, site.Acked, len(site.Unacked), site.Complete, site.Code); err != nil {
			return err
		}
	}
	return nil
}
