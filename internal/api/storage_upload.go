package api

import (
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/BSVanon/Anvil/internal/config"
	"github.com/BSVanon/Anvil/internal/storage"
	"github.com/bsv-blockchain/go-bsv-middleware/pkg/middleware"
	"github.com/bsv-blockchain/go-sdk/wallet"
)

var storageUploadProtocol = wallet.Protocol{
	SecurityLevel: wallet.SecurityLevelEveryAppAndCounterparty,
	Protocol:      "storage upload",
}

type storageUploadRequest struct {
	FileSize  json.RawMessage `json:"fileSize"`
	Retention json.RawMessage `json:"retentionPeriod"`
}

const invalidStoragePinMessage = "A SHA-256 hash must contain 64 hexadecimal digits."

// handleStorageUpload issues an upload URL to a customer, who pays the
// quoted price first (chargeStorage), or to the operator free.
func (s *Server) handleStorageUpload(w http.ResponseWriter, r *http.Request) {
	s.issueStorageUpload(w, r, "")
}

func (s *Server) handleAdminStorageUpload(w http.ResponseWriter, r *http.Request) {
	s.issueStorageUpload(w, r, "admin")
}

func (s *Server) issueStorageUpload(w http.ResponseWriter, r *http.Request, source string) {
	state := s.storageInstalled()
	if !state.active() {
		writeStorageDisabled(w)
		return
	}
	if state.drainingState() {
		writeStorageDraining(w, http.StatusForbidden)
		return
	}
	if s.nodeWallet == nil || state.advertiser == nil {
		writeCodedError(w, http.StatusServiceUnavailable, "ERR_INTERNAL_UPLOAD", "Storage uploads are unavailable.")
		return
	}
	if source == "" {
		window := time.Duration(state.store.Options().UploadWindowMinutes) * time.Minute
		r = s.paidResults.beginPaidResult(r, window)
	}
	var body storageUploadRequest
	var expectedHash string
	var invalidPin bool
	var err error
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxStorageQuoteBody))
	if source == "admin" {
		var admin struct {
			storageUploadRequest
			ExpectedSHA256 string `json:"sha256,omitempty"`
		}
		err = decoder.Decode(&admin)
		body, expectedHash = admin.storageUploadRequest, strings.TrimSpace(admin.ExpectedSHA256)
	} else {
		var customer struct {
			storageUploadRequest
			ExpectedSHA256 json.RawMessage `json:"sha256,omitempty"`
		}
		err = decoder.Decode(&customer)
		body = customer.storageUploadRequest
		pin := customer.ExpectedSHA256
		invalidPin = len(pin) != 0 && (string(pin) == "null" || json.Unmarshal(pin, &expectedHash) != nil)
	}
	if err != nil {
		writeCodedError(w, http.StatusBadRequest, "ERR_INVALID_SIZE", "The file size must be a positive integer.")
		return
	}
	fileSize, sizeErr := strconv.ParseInt(string(body.FileSize), 10, 64)
	if sizeErr != nil {
		writeCodedError(w, http.StatusBadRequest, "ERR_INVALID_SIZE", "The file size must be a positive integer.")
		return
	}
	retention, retentionErr := strconv.ParseInt(string(body.Retention), 10, 64)
	if retentionErr != nil {
		writeCodedError(w, http.StatusBadRequest, "ERR_NO_RETENTION_PERIOD", "You must specify the number of minutes to host the file.")
		return
	}
	if source == "" && replayPaidResult(w, r, func() bool {
		_, admitted := s.storageWriteCaller(w, r)
		return admitted && checkStorageUploadHash(w, state.store, strings.ToLower(expectedHash))
	}) {
		return
	}
	opts := state.store.Options()
	switch {
	case fileSize <= 0 || fileSize > opts.MaxObjectBytes:
		writeCodedError(w, http.StatusBadRequest, "ERR_INVALID_SIZE", "The file size must be a positive integer within this node's limit.")
		return
	case retention == 0:
		writeCodedError(w, http.StatusBadRequest, "ERR_NO_RETENTION_PERIOD", "You must specify the number of minutes to host the file.")
		return
	case retention < opts.MinRetentionMinutes || retention > opts.MaxRetentionMinutes:
		writeCodedError(w, http.StatusBadRequest, "ERR_INVALID_RETENTION_PERIOD", "The retention period is not accepted.")
		return
	}
	if invalidPin {
		writeCodedError(w, http.StatusBadRequest, "ERR_INVALID_HASH", invalidStoragePinMessage)
		return
	}
	expectedHash = strings.ToLower(expectedHash)
	if source == "admin" || expectedHash != "" {
		raw, err := hex.DecodeString(expectedHash)
		if err != nil || len(raw) != 32 {
			message := invalidStoragePinMessage
			if source == "admin" {
				message = "A SHA-256 hash is required."
			}
			writeCodedError(w, http.StatusBadRequest, "ERR_INVALID_HASH", message)
			return
		}
	}
	if !checkStorageUploadHash(w, state.store, expectedHash) {
		return
	}
	base, err := url.Parse(s.publicURL)
	if err != nil || base.Scheme != "https" || base.Host == "" {
		s.storageInternalError(w, "ERR_INTERNAL_UPLOAD", "upload public URL", err)
		return
	}
	restricted := source != "admin" && s.storageAllowMode() != config.AllowOpen
	var owner string
	if restricted {
		var admitted bool
		owner, admitted = s.storageWriteCaller(w, r)
		if !admitted {
			return
		}
	}
	// Refuse a file that cannot fit before anything is charged.
	if err := state.store.CheckFits(fileSize, retention); err != nil {
		s.writeStorageUploadError(w, err)
		return
	}
	grant := storageUploadGrant{size: fileSize, retention: retention, hash: expectedHash, customerPin: source == "" && expectedHash != ""}
	if source == "admin" {
		s.finishStorageUpload(w, r, state, grant, 0)
		return
	}
	price, err := state.pricer.Price(fileSize, retention)
	if err != nil {
		s.storageInternalError(w, "ERR_INTERNAL_UPLOAD", "upload price", err)
		return
	}
	serve := func(w http.ResponseWriter, r *http.Request, amount int64) {
		s.finishStorageUpload(w, r, state, grant, amount)
	}
	if restricted {
		s.chargeAdmittedStorage(w, r, owner, price, serve)
		return
	}
	s.chargeStorage(w, r, price, serve)
}

func checkStorageUploadHash(w http.ResponseWriter, store *storage.Store, hash string) bool {
	if store.IsHashBlocked(hash) {
		writeCodedError(w, http.StatusForbidden, "ERR_HASH_BLOCKED", "This content hash is blocked by the operator.")
		return false
	}
	if err := store.CheckHashAllowed(hash); errors.Is(err, storage.ErrHashBlocked) {
		writeCodedError(w, http.StatusForbidden, "ERR_HASH_BLOCKED", "This content hash is blocked by the operator.")
		return false
	} else if err != nil {
		writeCodedError(w, http.StatusServiceUnavailable, "ERR_INTERNAL_UPLOAD", "Storage uploads are temporarily unavailable.")
		return false
	}
	return true
}

// storageUploadGrant is a validated upload request.
type storageUploadGrant struct {
	size, retention int64
	hash            string // the required SHA-256 hex, or empty
	customerPin     bool
}

// finishStorageUpload reserves the space and issues the signed upload URL
// for a validated, settled upload; amount is what the caller was charged.
func (s *Server) finishStorageUpload(w http.ResponseWriter, r *http.Request, state *storageState, grant storageUploadGrant, amount int64) {
	fileSize, retention, expectedHash := grant.size, grant.retention, grant.hash
	opts := state.store.Options()
	objectID, err := storage.NewObjectID()
	if err != nil {
		s.storageInternalError(w, "ERR_INTERNAL_UPLOAD", "upload object ID", err)
		return
	}
	now := opts.Now()
	authorizedExpiry := now.Add(time.Duration(retention) * time.Minute).UTC().Truncate(time.Millisecond)
	reservationLifetime := time.Duration(opts.UploadWindowMinutes) * time.Minute
	if untilExpiry := authorizedExpiry.Sub(now); untilExpiry < reservationLifetime {
		reservationLifetime = untilExpiry
	}
	uploader := s.storageUploader(r)
	reserve := state.store.ReserveUpload
	if grant.customerPin {
		reserve = state.store.ReservePinnedUpload
	}
	reservation, err := reserve(
		objectID, fileSize, retention, uploader, authorizedExpiry, expectedHash,
		reservationLifetime,
	)
	if err != nil {
		s.writeStorageUploadError(w, err)
		return
	}
	expiryText := authorizedExpiry.Format("2006-01-02T15:04:05.000Z")
	signed := storageUploadString(fileSize, objectID, expiryText, uploader)
	mac, err := s.nodeWallet.CreateHMAC(r.Context(), wallet.CreateHMACArgs{
		EncryptionArgs: wallet.EncryptionArgs{
			ProtocolID: storageUploadProtocol, KeyID: "1",
			Counterparty: wallet.Counterparty{Type: wallet.CounterpartyTypeSelf},
		},
		Data: []byte(signed),
	}, "")
	if err != nil || mac == nil {
		state.store.Release(reservation.ID)
		s.storageInternalError(w, "ERR_INTERNAL_UPLOAD", "upload authorization", err)
		return
	}
	query := url.Values{}
	query.Set("fileSize", strconv.FormatInt(fileSize, 10))
	query.Set("objectID", objectID)
	query.Set("expiry", expiryText)
	query.Set("uploader", uploader)
	query.Set("hmac", hex.EncodeToString(mac.HMAC[:]))
	uploadURL := strings.TrimRight(s.publicURL, "/") + "/put?" + query.Encode()
	if req, ok := r.Context().Value(paidResultKey{}).(*paidResultRequest); ok {
		req.reservation = &reservation
		req.uploadStore = state.store
		req.reservationDeadline = time.Now().Add(min(req.window, reservation.Expires.Sub(opts.Now())))
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"status": "success", "uploadURL": uploadURL, "requiredHeaders": map[string]string{},
		"amount": amount, "description": "File can now be uploaded.",
	})
}

func (s *Server) storageUploader(r *http.Request) string {
	if identity, err := middleware.ShouldGetAuthenticatedIdentity(r.Context()); err == nil && identity != nil {
		return hex.EncodeToString(identity.Compressed())
	}
	return s.identityPub
}

func storageUploadString(size int64, objectID, expiry, uploader string) string {
	return "fileSize=" + strconv.FormatInt(size, 10) + "&objectID=" + objectID + "&expiry=" + expiry + "&uploader=" + uploader
}

func (s *Server) writeStorageUploadError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, storage.ErrCapReached), errors.Is(err, storage.ErrFloorReached):
		writeCodedError(w, http.StatusInsufficientStorage, "ERR_STORAGE_FULL", "This node cannot take a file of this size now.")
	case errors.Is(err, storage.ErrInvalidSize), errors.Is(err, storage.ErrObjectTooLarge):
		writeCodedError(w, http.StatusBadRequest, "ERR_INVALID_SIZE", "The file size is not accepted.")
	case errors.Is(err, storage.ErrInvalidRetention):
		writeCodedError(w, http.StatusBadRequest, "ERR_INVALID_RETENTION_PERIOD", "The retention period is not accepted.")
	default:
		s.storageInternalError(w, "ERR_INTERNAL_UPLOAD", "upload reserve", err)
	}
}
