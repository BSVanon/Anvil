package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/BSVanon/Anvil/internal/config"
)

type storageActionArgs struct {
	value, sha256, configPath string
	retention                 int64
	delete                    bool
	asJSON                    bool
}

func runStorageAction(sub string, args []string) (map[string]any, bool, error) {
	parsed, err := parseStorageActionArgs(sub, args)
	if err != nil {
		return nil, false, err
	}
	cfg, err := config.Load(parsed.configPath)
	if err != nil {
		return nil, parsed.asJSON, fmt.Errorf("config: %w", err)
	}
	if cfg.API.AuthToken == "" {
		return nil, parsed.asJSON, errors.New("api.auth_token is not set; the storage commands use the operator token")
	}
	var method, path string
	var body []byte
	switch sub {
	case "delete":
		method, path = http.MethodPost, "/admin/storage/delete"
		body, _ = json.Marshal(map[string]any{"target": parsed.value})
	case "block":
		method, path = http.MethodPost, "/admin/storage/blocklist"
		body, _ = json.Marshal(map[string]any{"sha256": parsed.value, "delete": parsed.delete})
	case "unblock":
		method, path = http.MethodDelete, "/admin/storage/blocklist/"+url.PathEscape(parsed.value)
	case "blocklist":
		method, path = http.MethodGet, "/admin/storage/blocklist"
	case "pull":
		method, path = http.MethodPost, "/admin/storage/pull"
		body, _ = json.Marshal(map[string]any{
			"sourceURL": parsed.value, "sha256": parsed.sha256, "retentionPeriod": parsed.retention,
		})
	}
	value, err := boxAdminCall(cfg, method, path, body)
	return value, parsed.asJSON, err
}

func parseStorageActionArgs(sub string, args []string) (storageActionArgs, error) {
	out := storageActionArgs{configPath: defaultConfigPath()}
	for i := 0; i < len(args); i++ {
		arg := args[i]
		name, value, hasValue := strings.Cut(strings.TrimLeft(arg, "-"), "=")
		switch {
		case arg == "-json" || arg == "--json":
			out.asJSON = true
		case arg == "-delete" || arg == "--delete":
			out.delete = true
		case arg == "-sha256" || arg == "--sha256" || (hasValue && name == "sha256"):
			if !hasValue {
				i++
				if i >= len(args) {
					return storageActionArgs{}, errors.New(storageUsage)
				}
				value = args[i]
			}
			out.sha256 = value
		case arg == "-retention" || arg == "--retention" || (hasValue && name == "retention"):
			if !hasValue {
				i++
				if i >= len(args) {
					return storageActionArgs{}, errors.New(storageUsage)
				}
				value = args[i]
			}
			minutes, err := strconv.ParseInt(value, 10, 64)
			if err != nil || minutes <= 0 {
				return storageActionArgs{}, errors.New("retention must be a positive whole number of minutes")
			}
			out.retention = minutes
		case arg == "-config" || arg == "--config" || (hasValue && name == "config"):
			if !hasValue {
				i++
				if i >= len(args) {
					return storageActionArgs{}, errors.New(storageUsage)
				}
				value = args[i]
			}
			out.configPath = value
		case strings.HasPrefix(arg, "-"):
			return storageActionArgs{}, errors.New(storageUsage)
		case out.value == "":
			out.value = arg
		default:
			return storageActionArgs{}, errors.New(storageUsage)
		}
	}
	switch sub {
	case "blocklist":
		if out.value != "" || out.delete || out.sha256 != "" || out.retention != 0 {
			return storageActionArgs{}, errors.New(storageUsage)
		}
	case "delete", "unblock":
		if out.value == "" || out.delete || out.sha256 != "" || out.retention != 0 {
			return storageActionArgs{}, errors.New(storageUsage)
		}
	case "block":
		if out.value == "" || out.sha256 != "" || out.retention != 0 {
			return storageActionArgs{}, errors.New(storageUsage)
		}
	case "pull":
		if out.value == "" || out.sha256 == "" || out.retention == 0 || out.delete {
			return storageActionArgs{}, errors.New(storageUsage)
		}
	default:
		return storageActionArgs{}, errors.New(storageUsage)
	}
	return out, nil
}
