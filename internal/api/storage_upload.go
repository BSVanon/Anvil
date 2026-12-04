package api

import (
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/BSVanon/Anvil/internal/storage"
	"github.com/bsv-blockchain/go-bsv-middleware/pkg/middleware"
	sdkstorage "github.com/bsv-blockchain/go-sdk/storage"
	"github.com/bsv-blockchain/go-sdk/wallet"
)

var storageUploadProtocol = wallet.Protocol{
	SecurityLevel: wallet.SecurityLevelEveryAppAndCounterparty,
	Protocol:      "storage upload",
}

type storageUploadRequest struct {
	FileSize       json.RawMessage `json:"fileSize"`
	Retention      json.RawMessage `json:"retentionPeriod"`
	ExpectedSHA256 string          `json:"sha256,omitempty"`
}

func (s *Server) handleStorageUpload(w http.ResponseWriter, r *http.Request) {
	if !s.operatorAuthorized(r) {
		writeCodedError(w, http.StatusForbidden, "ERR_UPLOADS_NOT_OFFERED", "Uploads are not offered to this identity.")
		return
	}
	s.issueStorageUpload(w, r, "")
}

func (s *Server) handleAdminStorageUpload(w http.ResponseWriter, r *http.Request) {
	s.issueStorageUpload(w, r, "admin")
}

func (s *Server) issueStorageUpload(w http.ResponseWriter, r *http.Request, source string) {
	state := s.storageInstalled()
	if state.store == nil {
		writeStorageDisabled(w)
		return
	}
	if s.nodeWallet == nil || state.advertiser == nil {
		writeCodedError(w, http.StatusServiceUnavailable, "ERR_INTERNAL_UPLOAD", "Storage uploads are unavailable.")
		return
	}
	var body storageUploadRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxStorageQuoteBody)).Decode(&body); err != nil {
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
	expectedHash := strings.ToLower(strings.TrimSpace(body.ExpectedSHA256))
	if source == "admin" {
		raw, err := hex.DecodeString(expectedHash)
		if err != nil || len(raw) != 32 {
			writeCodedError(w, http.StatusBadRequest, "ERR_INVALID_HASH", "A SHA-256 hash is required.")
			return
		}
		if state.store.IsHashBlocked(expectedHash) {
			writeCodedError(w, http.StatusForbidden, "ERR_HASH_BLOCKED", "This content hash is blocked by the operator.")
			return
		}
	} else {
		expectedHash = ""
	}
	if err := state.store.CheckHashAllowed(expectedHash); errors.Is(err, storage.ErrHashBlocked) {
		writeCodedError(w, http.StatusForbidden, "ERR_HASH_BLOCKED", "This content hash is blocked by the operator.")
		return
	} else if err != nil {
		writeCodedError(w, http.StatusServiceUnavailable, "ERR_INTERNAL_UPLOAD", "Storage uploads are temporarily unavailable.")
		return
	}
	base, err := url.Parse(s.publicURL)
	if err != nil || base.Scheme != "https" || base.Host == "" {
		s.storageInternalError(w, "ERR_INTERNAL_UPLOAD", "upload public URL", err)
		return
	}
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
	reservation, err := state.store.ReserveUpload(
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
	writeJSON(w, http.StatusOK, map[string]any{
		"status": "success", "uploadURL": uploadURL, "requiredHeaders": map[string]string{},
		"amount": int64(0), "description": "File can now be uploaded.",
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

func storagePutCORS(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Access-Control-Allow-Origin", "*")
		w.Header().Set("Access-Control-Allow-Methods", "PUT, OPTIONS")
		w.Header().Set("Access-Control-Allow-Headers", "Content-Type, Content-Length")
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func (s *Server) handleStoragePut(w http.ResponseWriter, r *http.Request) {
	state := s.storageInstalled()
	if state.store == nil {
		writeStorageDisabled(w)
		return
	}
	q := r.URL.Query()
	objectID := q.Get("objectID")
	if !storage.ValidObjectID(objectID) {
		writeCodedError(w, http.StatusBadRequest, "ERR_INVALID_OBJECT_ID", "Invalid object identifier.")
		return
	}
	size, err := strconv.ParseInt(q.Get("fileSize"), 10, 64)
	expiry, expiryErr := time.Parse(time.RFC3339, q.Get("expiry"))
	uploader := q.Get("uploader")
	if err != nil || size <= 0 || expiryErr != nil || uploader == "" {
		writeCodedError(w, http.StatusBadRequest, "ERR_INVALID_UPLOAD_METADATA", "Invalid upload metadata.")
		return
	}
	if !s.verifyStorageHMAC(r, storageUploadString(size, objectID, q.Get("expiry"), uploader), q.Get("hmac")) {
		writeCodedError(w, http.StatusUnauthorized, "ERR_INVALID_HMAC", "Invalid upload authorization.")
		return
	}
	reservation, ok := state.store.Reservation(objectID)
	if !ok {
		writeCodedError(w, http.StatusGone, "ERR_UPLOAD_EXPIRED", "The upload authorization has expired.")
		return
	}
	if reservation.Size != size || reservation.Uploader != uploader || !reservation.UploadExpiry.Equal(expiry) {
		writeCodedError(w, http.StatusUnauthorized, "ERR_INVALID_UPLOAD_METADATA", "Upload metadata does not match the reservation.")
		return
	}
	if r.ContentLength != size {
		writeCodedError(w, http.StatusBadRequest, "ERR_SIZE_MISMATCH", "Upload size does not match the authorization.")
		return
	}
	readDeadline := reservation.Expires.Add(time.Duration(state.store.Options().UploadWindowMinutes) * time.Minute)
	_ = http.NewResponseController(w).SetReadDeadline(readDeadline)
	obj, err := state.store.Put(objectID, io.LimitReader(r.Body, size+1), storage.PutMeta{MimeType: r.Header.Get("Content-Type")})
	if err != nil {
		s.writeStoragePutError(w, err)
		return
	}
	keep, err := state.store.AdvertiseObject(r.Context(), state.advertiser, obj.ID)
	if err != nil {
		if !keep {
			_ = state.store.Delete(obj.ID)
		}
		s.storageInternalError(w, "ERR_INTERNAL", "advertise upload", err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "success"})
}

func (s *Server) verifyStorageHMAC(r *http.Request, signed, encoded string) bool {
	raw, err := hex.DecodeString(encoded)
	if err != nil || len(raw) != 32 || s.nodeWallet == nil {
		return false
	}
	var mac [32]byte
	copy(mac[:], raw)
	result, err := s.nodeWallet.VerifyHMAC(r.Context(), wallet.VerifyHMACArgs{
		EncryptionArgs: wallet.EncryptionArgs{
			ProtocolID: storageUploadProtocol, KeyID: "1",
			Counterparty: wallet.Counterparty{Type: wallet.CounterpartyTypeSelf},
		},
		Data: []byte(signed), HMAC: mac,
	}, "")
	return err == nil && result != nil && subtle.ConstantTimeByteEq(boolByte(result.Valid), 1) == 1
}

func boolByte(v bool) uint8 {
	if v {
		return 1
	}
	return 0
}

func (s *Server) writeStoragePutError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, storage.ErrReservationNotFound):
		writeCodedError(w, http.StatusGone, "ERR_UPLOAD_EXPIRED", "The upload authorization has expired.")
	case errors.Is(err, storage.ErrHashMismatch):
		writeCodedError(w, http.StatusBadRequest, "ERR_HASH_MISMATCH", "The uploaded content does not match its SHA-256 hash.")
	case errors.Is(err, storage.ErrHashBlocked):
		writeCodedError(w, http.StatusForbidden, "ERR_HASH_BLOCKED", "This content hash is blocked by the operator.")
	case errors.Is(err, storage.ErrBlocklistUnavailable):
		writeCodedError(w, http.StatusServiceUnavailable, "ERR_INTERNAL_UPLOAD", "Storage uploads are temporarily unavailable.")
	case errors.Is(err, storage.ErrBodyTooLarge), errors.Is(err, storage.ErrSizeMismatch), errors.Is(err, storage.ErrEmptyBody):
		writeCodedError(w, http.StatusBadRequest, "ERR_SIZE_MISMATCH", "Upload size does not match the authorization.")
	case errors.Is(err, storage.ErrReservationBusy):
		writeCodedError(w, http.StatusConflict, "ERR_UPLOAD_IN_PROGRESS", "This upload is already in progress.")
	default:
		s.storageInternalError(w, "ERR_INTERNAL", "store upload", err)
	}
}

func (s *Server) handleStorageRenew(w http.ResponseWriter, r *http.Request) {
	if !s.operatorAuthorized(r) {
		writeCodedError(w, http.StatusForbidden, "ERR_RENEWALS_NOT_OFFERED", "Renewals are not offered to this identity.")
		return
	}
	state := s.storageInstalled()
	if state.store == nil {
		writeStorageDisabled(w)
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
	hash, err := sdkstorage.GetHashFromURL(body.UHRPURL)
	if err != nil {
		writeCodedError(w, http.StatusNotFound, "ERR_NOT_FOUND", "No stored file has this UHRP URL.")
		return
	}
	obj, ok, err := state.store.FindByHash(hex.EncodeToString(hash), "")
	if err != nil {
		s.storageInternalError(w, "ERR_INTERNAL_RENEW", "find renewal", err)
		return
	}
	if !ok || obj.AdvertOutpoint == "" {
		writeCodedError(w, http.StatusNotFound, "ERR_OLD_ADVERTISEMENT_NOT_FOUND", "The old advertisement was not found.")
		return
	}
	requestedExpiry := obj.Expiry + additionalMinutes*60
	newExpiry, _, err := state.store.RenewObject(r.Context(), state.advertiser, obj.ID, requestedExpiry)
	if err != nil {
		s.storageInternalError(w, "ERR_INTERNAL_RENEW", "renew advertisement", err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"status": "success", "prevExpiryTime": obj.Expiry, "newExpiryTime": newExpiry, "amount": int64(0),
	})
}
