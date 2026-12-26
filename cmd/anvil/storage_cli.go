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
	"github.com/BSVanon/Anvil/internal/storage"
)

const storageUsage = "usage: anvil storage status|files|blocklist | put <file> --retention <minutes> | delete <objectID|uhrp URL> | block|unblock <sha256> [--delete] | pull <https URL> --sha256 <hex> --retention <minutes> [-json] [-config path]"

// cmdStorage is the operator CLI for the storage host. The store is the
// running node's open database, so the commands call the node's operator
// routes (GET /admin/storage, GET /admin/storage/files) and print what they
// answer: the CLI and the admin API give the same results.
func cmdStorage(args []string) {
	value, asJSON, err := runStorage(args)
	if err != nil {
		fatal("storage: " + err.Error())
	}
	if asJSON {
		encoder := json.NewEncoder(os.Stdout)
		encoder.SetIndent("", "  ")
		_ = encoder.Encode(value)
		return
	}
	printStorageResult(os.Stdout, value)
}

func runStorage(args []string) (map[string]any, bool, error) {
	if len(args) == 0 {
		return nil, false, errors.New(storageUsage)
	}
	if args[0] == "put" {
		return runStoragePut(args[1:])
	}
	if args[0] == "delete" || args[0] == "block" || args[0] == "unblock" || args[0] == "blocklist" || args[0] == "pull" {
		return runStorageAction(args[0], args[1:])
	}
	sub := args[0]
	fs := flag.NewFlagSet("storage "+sub, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	configPath := fs.String("config", defaultConfigPath(), "path to config file")
	asJSON := fs.Bool("json", false, "print JSON")
	if err := fs.Parse(args[1:]); err != nil || len(fs.Args()) != 0 {
		return nil, false, errors.New(storageUsage)
	}
	path := ""
	switch sub {
	case "status":
		path = "/admin/storage"
	case "files":
		path = "/admin/storage/files"
	default:
		return nil, false, errors.New(storageUsage)
	}
	cfg, err := loadOperatorConfigCLI(*configPath)
	if err != nil {
		return nil, false, fmt.Errorf("config: %w", err)
	}
	if cfg.API.AuthToken == "" {
		return nil, false, errors.New("api.auth_token is not set; the storage commands use the operator token")
	}
	value, err := boxAdminCall(cfg, http.MethodGet, path, nil)
	return value, *asJSON, err
}

// printStorageResult prints a capacity read or a file list for a person.
func printStorageResult(out io.Writer, value map[string]any) {
	if uhrpURL, ok := value["uhrpUrl"].(string); ok {
		fmt.Fprintf(out, "uploaded: %s\n", uhrpURL)
		fmt.Fprintf(out, "size:     %s\n", storageSize(value["size"]))
		return
	}
	if hashes, ok := value["hashes"].([]any); ok {
		for _, hash := range hashes {
			fmt.Fprintln(out, hash)
		}
		if len(hashes) == 0 {
			fmt.Fprintln(out, "no blocked hashes")
		}
		return
	}
	if objectID, ok := value["objectID"].(string); ok {
		fmt.Fprintf(out, "deleted: %s\n", objectID)
		return
	}
	if hash, ok := value["sha256"].(string); ok {
		fmt.Fprintf(out, "blocked: %s\n", hash)
		fmt.Fprintf(out, "deleted: %.0f\n", value["deleted"])
		return
	}
	if files, ok := value["files"].([]any); ok {
		for _, raw := range files {
			f, _ := raw.(map[string]any)
			state := "live"
			if f["expired"] == true {
				state = "expired"
			}
			mime, _ := f["mime_type"].(string)
			if mime == "" {
				mime = "-"
			}
			fmt.Fprintf(out, "%v %s %s %s expires %s uploader=%v %v\n", f["object_id"], storageSize(f["size"]), mime, state,
				storageTime(f["expiryTime"]), f["uploader"], f["uhrpUrl"])
		}
		if len(files) == 0 {
			fmt.Fprintln(out, "no files")
		}
		if value["truncated"] == true {
			fmt.Fprintln(out, "(list cut short; more files are stored)")
		}
		return
	}
	if value["status"] == "success" {
		fmt.Fprintln(out, "ok")
		return
	}
	state := "off"
	if value["enabled"] == true {
		state = "on"
	}
	if value["draining"] == true {
		state = "draining"
	}
	free := "unknown"
	if value["free_disk"] != nil {
		free = storageSize(value["free_disk"])
	}
	fmt.Fprintf(out, "storage:   %s\n", state)
	mode, _ := value["allow"].(string)
	if mode == "" {
		mode = config.AllowOpen
	}
	fmt.Fprintf(out, "allow:     %s\n", mode)
	switch value["listing"] {
	case true:
		fmt.Fprintln(out, "listing:   on (each file gets a UHRP advert)")
	case false:
		fmt.Fprintln(out, "listing:   off (files are stored and served with no UHRP advert)")
	}
	fmt.Fprintf(out, "cap:       %s\n", storageSize(value["max_bytes"]))
	fmt.Fprintf(out, "used:      %s\n", storageSize(value["used"]))
	fmt.Fprintf(out, "reserved:  %s\n", storageSize(value["reserved"]))
	fmt.Fprintf(out, "free disk: %s\n", free)
	fmt.Fprintf(out, "floor:     %s\n", storageSize(value["floor"]))
	fmt.Fprintf(out, "max file:  %s\n", storageSize(value["max_object"]))
	fmt.Fprintf(out, "retention: %v to %v minutes\n", value["min_retention_minutes"], value["max_retention_minutes"])
	fmt.Fprintf(out, "price:     %s sats per GB-month\n", storageCount(value["price_per_gb_month_sats"]))
	fmt.Fprintf(out, "files:     %v\n", value["file_count"])
	if value["draining"] == true {
		fmt.Fprintf(out, "reason:    %v\n", value["draining_reason"])
		fmt.Fprintf(out, "last expiry: %s\n", storageTime(value["last_expiry"]))
	}
	fmt.Fprintf(out, "pending adverts: %v\n", value["pending_adverts"])
}

// storageSize prints a JSON byte count as "1.5G (1610612736 bytes)".
func storageSize(raw any) string {
	n, ok := raw.(float64)
	if !ok {
		return "-"
	}
	return fmt.Sprintf("%s (%.0f bytes)", storage.FormatBytes(int64(n)), n)
}

// storageCount prints a JSON integer as plain digits, or "-" when absent.
func storageCount(raw any) string {
	n, ok := raw.(float64)
	if !ok {
		return "-"
	}
	return fmt.Sprintf("%.0f", n)
}

func storageTime(raw any) string {
	n, ok := raw.(float64)
	if !ok {
		return "-"
	}
	return time.Unix(int64(n), 0).UTC().Format(time.RFC3339)
}
