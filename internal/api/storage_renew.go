package api

import (
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"strconv"

	filestorage "github.com/BSVanon/Anvil/internal/storage"
	"github.com/bsv-blockchain/go-bsv-middleware/pkg/middleware"
	sdkstorage "github.com/bsv-blockchain/go-sdk/storage"
)

// handleStorageRenew answers POST /renew {uhrpUrl, additionalMinutes}: it
// extends the caller's live file by additionalMinutes and replaces its
// advert. A customer renews only their own uploads and pays the quoted price
// for the file's size times the added minutes (chargeStorage); the operator
// renews any file free.
func (s *Server) handleStorageRenew(w http.ResponseWriter, r *http.Request) {
	state := s.storageInstalled()
	if !state.active() {
		writeStorageDisabled(w)
		return
	}
	if state.drainingState() {
		writeStorageDraining(w, http.StatusForbidden)
		return
	}
	var body struct {
		UHRPURL           string          `json:"uhrpUrl"`
		AdditionalMinutes json.RawMessage `json:"additionalMinutes"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxStorageQuoteBody)).Decode(&body); err != nil || body.UHRPURL == "" || len(body.AdditionalMinutes) == 0 || string(body.AdditionalMinutes) == "null" {
		writeCodedError(w, http.StatusBadRequest, "ERR_MISSING_FIELDS", "Missing uhrpUrl or additionalMinutes.")
		return
	}
	additionalMinutes, err := strconv.ParseInt(string(body.AdditionalMinutes), 10, 64)
	if err != nil || additionalMinutes < 0 || additionalMinutes > state.opts.MaxRetentionMinutes {
		writeCodedError(w, http.StatusBadRequest, "ERR_INVALID_TIME", "Additional minutes must be a positive integer.")
		return
	}
	if additionalMinutes == 0 {
		writeCodedError(w, http.StatusBadRequest, "ERR_MISSING_FIELDS", "Missing uhrpUrl or additionalMinutes.")
		return
	}
	uploader := ""
	if !s.operatorAuthorized(r) {
		identity, err := middleware.ShouldGetAuthenticatedIdentity(r.Context())
		if err != nil || identity == nil {
			writeCodedError(w, http.StatusUnauthorized, "ERR_BRC31_REQUIRED", "This route requires BRC-31 authentication.")
			return
		}
		uploader = hex.EncodeToString(identity.Compressed())
	}
	hash, err := sdkstorage.GetHashFromURL(body.UHRPURL)
	if err != nil {
		writeCodedError(w, http.StatusNotFound, "ERR_NOT_FOUND", "No stored file has this UHRP URL.")
		return
	}
	obj, ok, err := state.store.FindByHash(hex.EncodeToString(hash), uploader)
	if err != nil {
		s.storageInternalError(w, "ERR_INTERNAL_RENEW", "find renewal", err)
		return
	}
	if !ok {
		writeCodedError(w, http.StatusNotFound, "ERR_OLD_ADVERTISEMENT_NOT_FOUND", "The old advertisement was not found.")
		return
	}
	// The object's advert lock is taken before the charge and held to the end
	// of the request, so a paid renewal is not refused afterwards by a
	// concurrent renewal, the expiry sweep or a takedown. A busy lock or a
	// pending renewal is a retryable refusal before any charge.
	obj, hold, err := state.store.ReserveRenewal(r.Context(), obj.ID)
	switch {
	case errors.Is(err, filestorage.ErrAdvertisementBusy):
		writeRenewRetry(w, "1", "ERR_STORAGE_BUSY", "The file's advertisement is being processed. Retry shortly.")
		return
	case errors.Is(err, filestorage.ErrRenewalPending):
		writeRenewRetry(w, "60", "ERR_RENEWAL_PENDING", "A renewal of this file is waiting to be admitted. Retry in a minute.")
		return
	case errors.Is(err, filestorage.ErrOldAdvertUnavailable), errors.Is(err, filestorage.ErrTakedown), errors.Is(err, os.ErrNotExist):
		writeCodedError(w, http.StatusNotFound, "ERR_OLD_ADVERTISEMENT_NOT_FOUND", "The old advertisement was not found.")
		return
	case err != nil:
		s.storageInternalError(w, "ERR_INTERNAL_RENEW", "find renewal", err)
		return
	}
	defer hold.Release()
	if obj.AdvertOutpoint == "" {
		writeCodedError(w, http.StatusNotFound, "ERR_OLD_ADVERTISEMENT_NOT_FOUND", "The old advertisement was not found.")
		return
	}
	if state.advertiser == nil {
		writeCodedError(w, http.StatusServiceUnavailable, "ERR_INTERNAL_RENEW", "Storage renewals are unavailable.")
		return
	}
	price, err := state.pricer.Price(obj.Size, additionalMinutes)
	if err != nil {
		s.storageInternalError(w, "ERR_INTERNAL_RENEW", "renewal price", err)
		return
	}
	s.chargeStorage(w, r, price, func(w http.ResponseWriter, r *http.Request, amount int64) {
		prev, newExpiry, _, err := state.store.RenewHeldBy(r.Context(), state.advertiser, hold, uploader, additionalMinutes*60)
		if err != nil {
			s.storageInternalError(w, "ERR_INTERNAL_RENEW", "renew advertisement", err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"status": "success", "prevExpiryTime": prev, "newExpiryTime": newExpiry, "amount": amount,
		})
	})
}

// writeRenewRetry answers a retryable 503 with a Retry-After, before any
// charge.
func writeRenewRetry(w http.ResponseWriter, retryAfter, code, description string) {
	w.Header().Set("Retry-After", retryAfter)
	writeCodedError(w, http.StatusServiceUnavailable, code, description)
}
