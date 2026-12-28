package api

import (
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/BSVanon/Anvil/internal/netguard"
	"github.com/BSVanon/Anvil/internal/storage"
	sdkstorage "github.com/bsv-blockchain/go-sdk/storage"
)

type storageBlockRequest struct {
	SHA256 string `json:"sha256"`
	Delete bool   `json:"delete"`
}

func (s *Server) handleAdminStorageDelete(w http.ResponseWriter, r *http.Request) {
	state := s.storageInstalled()
	if !state.active() {
		writeStorageDisabled(w)
		return
	}
	var body struct {
		Target string `json:"target"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxStorageQuoteBody)).Decode(&body); err != nil || body.Target == "" {
		writeCodedError(w, http.StatusBadRequest, "ERR_INVALID_OBJECT_ID", "An object ID or UHRP URL is required.")
		return
	}
	id, err := storageDeleteTarget(state.store, body.Target)
	if err != nil {
		writeCodedError(w, http.StatusNotFound, "ERR_NOT_FOUND", "No stored file matches this target.")
		return
	}
	if err := state.store.TakedownObject(r.Context(), state.advertiser, id); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			writeCodedError(w, http.StatusNotFound, "ERR_NOT_FOUND", "No stored file matches this target.")
			return
		}
		s.storageInternalError(w, "ERR_INTERNAL", "storage takedown", err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"status": "success", "objectID": id})
}

func storageDeleteTarget(store *storage.Store, target string) (string, error) {
	target = strings.TrimSpace(target)
	if storage.ValidObjectID(target) {
		return target, nil
	}
	if parsed, err := url.Parse(target); err == nil {
		parts := strings.Split(strings.Trim(parsed.Path, "/"), "/")
		if len(parts) == 2 && parts[0] == "cdn" && storage.ValidObjectID(parts[1]) {
			return parts[1], nil
		}
	}
	hash, err := sdkstorage.GetHashFromURL(target)
	if err != nil {
		return "", err
	}
	obj, ok, err := store.FindByHash(hex.EncodeToString(hash), "")
	if err != nil || !ok {
		if err == nil {
			err = os.ErrNotExist
		}
		return "", err
	}
	return obj.ID, nil
}

func (s *Server) handleAdminStorageBlocklist(w http.ResponseWriter, _ *http.Request) {
	store := s.storageStore()
	if store == nil {
		writeStorageDisabled(w)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"status": "success", "hashes": store.BlockedHashes()})
}

// errBlocklistTakedownIncomplete is logged when block --delete leaves a marked
// object for the retry pass; each object's own error is logged as it happens.
var errBlocklistTakedownIncomplete = errors.New("blocklist takedown incomplete")

func (s *Server) handleAdminStorageBlock(w http.ResponseWriter, r *http.Request) {
	state := s.storageInstalled()
	if !state.active() {
		writeStorageDisabled(w)
		return
	}
	var body storageBlockRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxStorageQuoteBody)).Decode(&body); err != nil {
		writeCodedError(w, http.StatusBadRequest, "ERR_INVALID_HASH", "A SHA-256 hash is required.")
		return
	}
	if err := state.store.BlockHash(body.SHA256); err != nil {
		s.writeBlocklistChangeError(w, "block hash", err)
		return
	}
	deleted := 0
	if body.Delete {
		objects, err := state.store.MarkTakedownsByHash(body.SHA256)
		if err != nil {
			s.storageInternalError(w, "ERR_INTERNAL", "blocklist objects", err)
			return
		}
		failed := 0
		for _, obj := range objects {
			if err := state.store.TakedownObject(r.Context(), state.advertiser, obj.ID); err != nil {
				failed++
				if s.logger != nil {
					s.logger.Warn("storage request failed", "operation", "blocklist takedown", "error_class", netguard.ErrorClass(err))
				}
				continue
			}
			deleted++
		}
		if failed > 0 {
			s.storageInternalError(w, "ERR_INTERNAL", "blocklist takedown", errBlocklistTakedownIncomplete)
			return
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"status": "success", "sha256": strings.ToLower(strings.TrimSpace(body.SHA256)), "deleted": deleted})
}

// writeBlocklistChangeError answers a failed block or unblock: only a
// malformed hash is the caller's 400; a blocklist that failed to load names the
// repair (operator routes only); any other failure, such as a write error, is
// the fixed-message 500.
func (s *Server) writeBlocklistChangeError(w http.ResponseWriter, operation string, err error) {
	switch {
	case errors.Is(err, storage.ErrInvalidHash):
		writeCodedError(w, http.StatusBadRequest, "ERR_INVALID_HASH", "A SHA-256 hash is required.")
	case errors.Is(err, storage.ErrBlocklistRepair):
		writeCodedError(w, http.StatusServiceUnavailable, "ERR_BLOCKLIST_UNAVAILABLE", storage.BlocklistRepairText+".")
	default:
		s.storageInternalError(w, "ERR_INTERNAL", operation, err)
	}
}

func (s *Server) handleAdminStorageUnblock(w http.ResponseWriter, r *http.Request) {
	store := s.storageStore()
	if store == nil {
		writeStorageDisabled(w)
		return
	}
	if err := store.UnblockHash(r.PathValue("sha256")); err != nil {
		s.writeBlocklistChangeError(w, "unblock hash", err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"status": "success"})
}

type storagePullRequest struct {
	SourceURL string `json:"sourceURL"`
	SHA256    string `json:"sha256"`
	Retention int64  `json:"retentionPeriod"`
}

func (s *Server) handleAdminStoragePull(w http.ResponseWriter, r *http.Request) {
	state := s.storageInstalled()
	if !state.active() {
		writeStorageDisabled(w)
		return
	}
	if state.drainingState() {
		writeStorageDraining(w, http.StatusForbidden)
		return
	}
	if state.advertiser == nil {
		writeCodedError(w, http.StatusServiceUnavailable, "ERR_INTERNAL", "Storage pull is unavailable.")
		return
	}
	var body storagePullRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxStorageQuoteBody)).Decode(&body); err != nil {
		writeCodedError(w, http.StatusBadRequest, "ERR_PULL_SOURCE", "A source URL, SHA-256 hash and retention period are required.")
		return
	}
	hash := strings.ToLower(strings.TrimSpace(body.SHA256))
	rawHash, err := hex.DecodeString(hash)
	if err != nil || len(rawHash) != 32 {
		writeCodedError(w, http.StatusBadRequest, "ERR_INVALID_HASH", "A SHA-256 hash is required.")
		return
	}
	if err := state.store.CheckHashAllowed(hash); errors.Is(err, storage.ErrHashBlocked) {
		writeCodedError(w, http.StatusForbidden, "ERR_HASH_BLOCKED", "This content hash is blocked by the operator.")
		return
	} else if err != nil {
		writeCodedError(w, http.StatusServiceUnavailable, "ERR_INTERNAL", "Storage uploads are temporarily unavailable.")
		return
	}
	opts := state.store.Options()
	if body.Retention < opts.MinRetentionMinutes || body.Retention > opts.MaxRetentionMinutes {
		writeCodedError(w, http.StatusBadRequest, "ERR_INVALID_RETENTION_PERIOD", "The retention period is not accepted.")
		return
	}
	source, err := url.Parse(body.SourceURL)
	if err != nil || netguard.CheckPublicURL(source) != nil {
		writeCodedError(w, http.StatusBadRequest, "ERR_PULL_SOURCE", "The pull source is not an allowed public HTTPS URL.")
		return
	}
	if err := state.store.CheckFits(1, body.Retention); err != nil {
		s.writeStorageUploadError(w, err)
		return
	}
	request, err := http.NewRequestWithContext(r.Context(), http.MethodGet, source.String(), nil)
	if err != nil {
		writeCodedError(w, http.StatusBadRequest, "ERR_PULL_SOURCE", "The pull source is invalid.")
		return
	}
	client := netguard.PublicClient(netguard.Options{})
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	response, err := netguard.PublicDo(client, request)
	if err != nil {
		writeCodedError(w, http.StatusBadGateway, "ERR_PULL_SOURCE", "The pull source could not be reached.")
		return
	}
	defer response.Body.Close()
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		writeCodedError(w, http.StatusBadGateway, "ERR_PULL_SOURCE", "The pull source did not return content directly.")
		return
	}
	declared := response.ContentLength
	mayBeShort := declared < 0
	if mayBeShort {
		declared = opts.MaxObjectBytes
	}
	if declared <= 0 || declared > opts.MaxObjectBytes {
		writeCodedError(w, http.StatusBadRequest, "ERR_INVALID_SIZE", "The pull source size is not accepted.")
		return
	}
	ttl := time.Duration(opts.UploadWindowMinutes) * time.Minute
	reservation, err := state.store.ReserveHashed(declared, body.Retention, s.identityPub, hash, ttl)
	if err != nil {
		s.writeStorageUploadError(w, err)
		return
	}
	defer state.store.Release(reservation.ID)
	obj, err := state.store.Put(reservation.ID, io.LimitReader(response.Body, declared+1), storage.PutMeta{
		MimeType: response.Header.Get("Content-Type"), SizeMayBeLess: mayBeShort,
	})
	if err != nil {
		s.writeStoragePutError(w, err)
		return
	}
	keep := true // a node that does not list mints nothing, so no wallet read
	if state.store.Listing() {
		keep, err = state.store.AdvertiseObject(r.Context(), state.advertiser, obj.ID)
	}
	if err != nil {
		if !keep {
			_ = state.store.Delete(obj.ID)
		} else {
			state.store.ReportStored(obj)
		}
		s.storageInternalError(w, "ERR_INTERNAL", "advertise pull", err)
		return
	}
	state.store.ReportStored(obj)
	uhrpURL, err := sdkstorage.GetURLForHash(rawHash)
	if err != nil {
		s.storageInternalError(w, "ERR_INTERNAL", "pull UHRP URL", err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"status": "success", "objectID": obj.ID, "uhrpUrl": uhrpURL, "size": obj.Size,
	})
}
