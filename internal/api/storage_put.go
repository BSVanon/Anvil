package api

import (
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"strconv"
	"time"

	"github.com/BSVanon/Anvil/internal/storage"
	"github.com/bsv-blockchain/go-sdk/wallet"
)

func storagePutCORS(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Access-Control-Allow-Origin", "*")
		w.Header().Set("Access-Control-Allow-Methods", "PUT, OPTIONS")
		w.Header().Set("Access-Control-Allow-Headers", "Content-Type, Content-Length")
		w.Header().Set("Access-Control-Expose-Headers", "Retry-After")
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
	s.paidResults.consumeUpload(objectID)
	keep, err := state.store.AdvertiseObject(r.Context(), state.advertiser, obj.ID)
	if err != nil {
		if !keep {
			_ = state.store.Delete(obj.ID)
		} else {
			state.store.ReportStored(obj)
		}
		s.storageInternalError(w, "ERR_INTERNAL", "advertise upload", err)
		return
	}
	state.store.ReportStored(obj)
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
