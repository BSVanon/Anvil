package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/BSVanon/Anvil/internal/config"
	"github.com/BSVanon/Anvil/internal/netguard"
	sdkstorage "github.com/bsv-blockchain/go-sdk/storage"
)

type storagePutArgs struct {
	path, configPath string
	retention        int64
	asJSON           bool
}

func runStoragePut(args []string) (map[string]any, bool, error) {
	parsed, err := parseStoragePutArgs(args)
	if err != nil {
		return nil, false, err
	}
	file, err := os.Open(parsed.path)
	if err != nil {
		return nil, parsed.asJSON, err
	}
	hasher := sha256.New()
	size, hashErr := io.Copy(hasher, file)
	closeErr := file.Close()
	if hashErr != nil {
		return nil, parsed.asJSON, hashErr
	}
	if closeErr != nil {
		return nil, parsed.asJSON, closeErr
	}
	if size <= 0 {
		return nil, parsed.asJSON, errors.New("the upload file is empty")
	}
	hash := hex.EncodeToString(hasher.Sum(nil))
	cfg, err := config.Load(parsed.configPath)
	if err != nil {
		return nil, parsed.asJSON, fmt.Errorf("config: %w", err)
	}
	body, _ := json.Marshal(map[string]any{
		"fileSize": size, "retentionPeriod": parsed.retention, "sha256": hash,
	})
	issued, err := boxAdminCall(cfg, http.MethodPost, "/admin/storage/upload", body)
	if err != nil {
		return nil, parsed.asJSON, err
	}
	uploadURL, _ := issued["uploadURL"].(string)
	if uploadURL == "" {
		return nil, parsed.asJSON, errors.New("the node returned no upload URL")
	}
	file, err = os.Open(parsed.path)
	if err != nil {
		return nil, parsed.asJSON, err
	}
	defer file.Close()
	request, err := http.NewRequest(http.MethodPut, uploadURL, file)
	if err != nil {
		return nil, parsed.asJSON, err
	}
	request.ContentLength = size
	contentType := mime.TypeByExtension(filepath.Ext(parsed.path))
	if contentType == "" {
		contentType = "application/octet-stream"
	}
	request.Header.Set("Content-Type", contentType)
	response, err := netguard.TrustedClient(netguard.Options{Timeout: 30 * time.Minute}).Do(request)
	if err != nil {
		return nil, parsed.asJSON, fmt.Errorf("upload: %w", err)
	}
	defer response.Body.Close()
	var answer map[string]any
	if err := json.NewDecoder(io.LimitReader(response.Body, 64<<10)).Decode(&answer); err != nil {
		return nil, parsed.asJSON, fmt.Errorf("upload answered %d without JSON", response.StatusCode)
	}
	if response.StatusCode != http.StatusOK {
		code, _ := answer["code"].(string)
		description, _ := answer["description"].(string)
		return nil, parsed.asJSON, fmt.Errorf("upload answered %d: %s: %s", response.StatusCode, code, description)
	}
	uhrpURL, err := sdkstorage.GetURLForHash(hasher.Sum(nil))
	if err != nil {
		return nil, parsed.asJSON, err
	}
	answer["uhrpUrl"] = uhrpURL
	answer["size"] = size
	return answer, parsed.asJSON, nil
}

func parseStoragePutArgs(args []string) (storagePutArgs, error) {
	out := storagePutArgs{configPath: defaultConfigPath()}
	for i := 0; i < len(args); i++ {
		arg := args[i]
		name, value, hasValue := strings.Cut(strings.TrimLeft(arg, "-"), "=")
		switch {
		case arg == "-json" || arg == "--json":
			out.asJSON = true
		case arg == "-retention" || arg == "--retention" || (hasValue && name == "retention"):
			if !hasValue {
				i++
				if i >= len(args) {
					return storagePutArgs{}, errors.New(storageUsage)
				}
				value = args[i]
			}
			minutes, err := strconv.ParseInt(value, 10, 64)
			if err != nil || minutes <= 0 {
				return storagePutArgs{}, errors.New("retention must be a positive whole number of minutes")
			}
			out.retention = minutes
		case arg == "-config" || arg == "--config" || (hasValue && name == "config"):
			if !hasValue {
				i++
				if i >= len(args) {
					return storagePutArgs{}, errors.New(storageUsage)
				}
				value = args[i]
			}
			out.configPath = value
		case strings.HasPrefix(arg, "-"):
			return storagePutArgs{}, errors.New(storageUsage)
		case out.path == "":
			out.path = arg
		default:
			return storagePutArgs{}, errors.New(storageUsage)
		}
	}
	if out.path == "" || out.retention == 0 {
		return storagePutArgs{}, errors.New(storageUsage)
	}
	return out, nil
}
