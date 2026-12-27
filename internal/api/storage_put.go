package api

import (
	"context"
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
	rc := http.NewResponseController(w)
	_ = rc.SetReadDeadline(readDeadline)
	extendStoragePutWrite(r, rc, readDeadline)
	body := &storagePutBody{r: io.LimitReader(r.Body, size+1), atEnd: func() { clearStoragePutWrite(rc) }}
	obj, err := state.store.Put(objectID, body, storage.PutMeta{MimeType: r.Header.Get("Content-Type")})
	if err != nil {
		armStoragePutAnswer(rc)
		s.writeStoragePutError(w, err)
		return
	}
	s.paidResults.consumeUpload(objectID)
	// The upload is committed and its authorization used: the advert is the
	// node's work from here, not the request's (storagePutFinalizeTimeout).
	// A node that does not list mints nothing, so a new file needs no wallet
	// read here; the advert pass still recovers listing-era mints.
	finalize, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), storagePutFinalizeTimeout)
	keep := true
	if state.store.Listing() {
		keep, err = state.store.AdvertiseObject(finalize, state.advertiser, obj.ID)
	}
	cancel()
	armStoragePutAnswer(rc)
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

// extendStoragePutWrite keeps the listener's write timeout from ending the
// request while the body is still coming in. The timeout was armed when the
// request arrived, so a slow upload can pass it before it finishes. It only
// ever moves the deadline later: a listener with no write timeout is left
// without one, and one with a timeout, armed at most that long ago, gets
// a deadline no earlier than now plus that timeout, and the end of the
// upload window plus one step if that is later. The answer is armed again
// just before it is written (armStoragePutAnswer).
func extendStoragePutWrite(r *http.Request, rc *http.ResponseController, windowEnd time.Time) {
	srv, _ := r.Context().Value(http.ServerContextKey).(*http.Server)
	if srv == nil || srv.WriteTimeout <= 0 {
		return
	}
	deadline := time.Now().Add(srv.WriteTimeout)
	if end := windowEnd.Add(cdnWriteStep); end.After(deadline) {
		deadline = end
	}
	_ = rc.SetWriteDeadline(deadline)
}

// storagePutFinalizeTimeout bounds the advert that follows a committed upload.
// Once the file is committed the authorization is used, so a client that
// resets the connection (or an HTTP/1.1 read deadline that passes) must not
// cancel the wallet's CreateAction: a cancelled mint used to delete the paid
// file while its authorization stayed used. The advert therefore runs on a
// context the node owns, cut only by this limit; a mint that ends on it keeps
// the file for the advert reconciliation (storage.Store.RetryAdvertisements).
// Two minutes leaves room for the wallet's own 30-second broadcast limit and
// the in-process overlay submit, and still ends a stuck context-aware call.
const storagePutFinalizeTimeout = 2 * time.Minute

// storagePutBody clears the write deadline the moment the body has been read
// to its end: EOF from the body, or the size+1 limit that catches an
// over-long one. Everything after that point, the temporary file's sync, the
// commit, the paid-result rewrite and the advert, then runs with no write
// deadline (clearStoragePutWrite). The read deadline still bounds the body.
type storagePutBody struct {
	r       io.Reader
	atEnd   func()
	cleared bool
}

func (b *storagePutBody) Read(p []byte) (int, error) {
	n, err := b.r.Read(p)
	if err == io.EOF && !b.cleared {
		b.cleared = true
		b.atEnd()
	}
	return n, err
}

// clearStoragePutWrite removes the write deadline once the body is in. On
// HTTP/2 the stream's own timer resets the stream and cancels the request
// context when the deadline passes, even with nothing to write, and that would
// abort a slow commit or the advert and lose the paid answer. A cleared
// deadline cannot end the request earlier than the listener's own would. The
// answer is armed again just before it is written (armStoragePutAnswer).
func clearStoragePutWrite(rc *http.ResponseController) {
	_ = rc.SetWriteDeadline(time.Time{})
}

// armStoragePutAnswer gives the answer a fresh write step from now, however
// long the body, the store and the advert took. It is called just before an
// answer is written; from the end of the body to then the deadline is cleared
// instead (clearStoragePutWrite), as a set one could end the request early.
func armStoragePutAnswer(rc *http.ResponseController) {
	_ = rc.SetWriteDeadline(time.Now().Add(cdnWriteStep))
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
