package api

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/BSVanon/Anvil/internal/netguard"
	"github.com/BSVanon/Anvil/internal/storage"
)

// maxStorageQuoteBody bounds the POST /quote body: two numbers in JSON.
const maxStorageQuoteBody = 4 << 10

// The public storage routes. The route scans (x402 catalog, release props)
// read the wrapper calls in each Handle call, so every pattern spells them
// out. POST /quote shares the open-route limiter; GET /cdn shares the
// messagebox limiter, as the feed read does.
func (s *Server) registerStorageRoutes() {
	s.mux.HandleFunc("POST /quote", s.openPublic(s.handleStorageQuote))
	s.mux.HandleFunc("OPTIONS /quote", cors(func(w http.ResponseWriter, r *http.Request) {}))
	s.mux.Handle("GET /cdn/{objectID}", storageCDNCORS(messageboxRateLimit(s.messageboxLimiter, http.HandlerFunc(s.handleStorageCDN))))
	s.mux.Handle("OPTIONS /cdn/{objectID}", storageCDNCORS(messageboxRateLimit(s.messageboxLimiter, http.HandlerFunc(s.handleStorageCDN))))
	s.mux.Handle("PUT /put", storagePutCORS(messageboxRateLimit(s.messageboxLimiter, http.HandlerFunc(s.handleStoragePut))))
	s.mux.Handle("OPTIONS /put", storagePutCORS(messageboxRateLimit(s.messageboxLimiter, http.HandlerFunc(s.handleStoragePut))))
}

// handleStorageQuote is the reference storage server's POST /quote: no login,
// no payment, body {fileSize (bytes), retentionPeriod (minutes)}, answer
// 200 {quote: satoshis}. It checks the file would fit now and reserves
// nothing; space is reserved when an upload starts.
//
// With storage off it answers 200 with the canonical error body, as the stub
// it replaces did, so a client probing several hosts reads "no quote here"
// without a failed request.
func (s *Server) handleStorageQuote(w http.ResponseWriter, r *http.Request) {
	state := s.storageInstalled()
	if !state.active() {
		writeCodedError(w, http.StatusOK, "ERR_STORAGE_DISABLED", "Storage is not enabled on this node.")
		return
	}
	if state.drainingState() {
		writeStorageDraining(w, http.StatusOK)
		return
	}
	var body map[string]json.RawMessage
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxStorageQuoteBody))
	if err == nil {
		_ = json.Unmarshal(raw, &body) // an unreadable body has no fields, as in the reference
	}
	size, sizePresent, sizeValid := quoteNumber(body["fileSize"])
	retention, retentionPresent, retentionValid := quoteNumber(body["retentionPeriod"])
	opts := state.store.Options()
	switch {
	case !sizePresent:
		writeCodedError(w, http.StatusBadRequest, "ERR_NO_SIZE", "Provide the size of the file you want to host.")
	case !retentionPresent:
		writeCodedError(w, http.StatusBadRequest, "ERR_NO_RETENTION_PERIOD", "Specify the number of minutes to host the file.")
	case !sizeValid || size <= 0:
		writeCodedError(w, http.StatusBadRequest, "ERR_INVALID_SIZE", "The file size must be an integer.")
	case size > opts.MaxObjectBytes:
		writeCodedError(w, http.StatusBadRequest, "ERR_INVALID_SIZE", fmt.Sprintf("The file size must not exceed %d bytes.", opts.MaxObjectBytes))
	case !retentionValid || retention < opts.MinRetentionMinutes:
		writeCodedError(w, http.StatusBadRequest, "ERR_INVALID_RETENTION_PERIOD",
			fmt.Sprintf("The retention period must be an integer and must be at least %d minutes.", opts.MinRetentionMinutes))
	case retention > opts.MaxRetentionMinutes:
		writeCodedError(w, http.StatusBadRequest, "ERR_INVALID_RETENTION_PERIOD",
			fmt.Sprintf("The retention period must not exceed %d minutes.", opts.MaxRetentionMinutes))
	default:
		s.answerStorageQuote(w, state, size, retention)
	}
}

func (s *Server) answerStorageQuote(w http.ResponseWriter, state *storageState, size, retention int64) {
	if err := state.store.CheckFits(size, retention); err != nil {
		switch {
		case errors.Is(err, storage.ErrCapReached), errors.Is(err, storage.ErrFloorReached):
			writeCodedError(w, http.StatusInsufficientStorage, "ERR_STORAGE_FULL", "This node cannot take a file of this size now.")
		case errors.Is(err, storage.ErrInvalidSize), errors.Is(err, storage.ErrObjectTooLarge):
			writeCodedError(w, http.StatusBadRequest, "ERR_INVALID_SIZE", "The file size is not accepted.")
		case errors.Is(err, storage.ErrInvalidRetention):
			writeCodedError(w, http.StatusBadRequest, "ERR_INVALID_RETENTION_PERIOD", "The retention period is not accepted.")
		default:
			s.storageInternalError(w, "ERR_INTERNAL", "quote", err)
		}
		return
	}
	price, err := state.pricer.Price(size, retention)
	if err != nil || price < 0 {
		s.storageInternalError(w, "ERR_INTERNAL", "quote", err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]int64{"quote": price})
}

// storageInternalError answers a coded 500 and logs the failure without the
// request: no address and no identity. The error text is logged as is, and a
// file error can carry a path under the data dir, so these logs are for the
// operator only and never reach the response.
func (s *Server) storageInternalError(w http.ResponseWriter, code, operation string, err error) {
	if s.logger != nil {
		s.logger.Warn("storage request failed", "operation", operation, "error_class", netguard.ErrorClass(err))
	}
	writeCodedError(w, http.StatusInternalServerError, code, "An internal error has occurred.")
}

// quoteNumber reads a /quote field as the reference server does: a missing,
// null, false, 0 or empty-string value is absent (JavaScript falsy);
// anything else is present and valid only when it is a whole number, given
// as a JSON number or a numeric string.
func quoteNumber(raw json.RawMessage) (value int64, present, valid bool) {
	text := strings.TrimSpace(string(raw))
	switch text {
	case "", "null", "false", `""`:
		return 0, false, false
	}
	if strings.HasPrefix(text, `"`) {
		var str string
		if json.Unmarshal(raw, &str) != nil {
			return 0, true, false
		}
		text = strings.TrimSpace(str)
		if text == "" {
			return 0, true, true // Number("  ") is 0: present, then refused as not positive
		}
	} else if number, err := strconv.ParseFloat(text, 64); err == nil && number == 0 {
		return 0, false, false
	}
	number, err := strconv.ParseFloat(text, 64)
	if err != nil || math.IsNaN(number) || math.IsInf(number, 0) || number != math.Trunc(number) ||
		number >= math.MaxInt64 || number <= math.MinInt64 {
		return 0, true, false
	}
	return int64(number), true, true
}

// storageCDNCORS answers the preflight for the download route. It allows the
// Range header and exposes the range answer headers, which the shared cors()
// helper does not. The route never uses cookie credentials.
func storageCDNCORS(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Access-Control-Allow-Origin", "*")
		h.Set("Access-Control-Allow-Methods", "GET, HEAD, OPTIONS")
		h.Set("Access-Control-Allow-Headers", "Range, If-Range, If-None-Match, If-Modified-Since, Content-Type")
		h.Set("Access-Control-Expose-Headers", "Accept-Ranges, Content-Range, Content-Length, Content-Type, ETag, Last-Modified, Retry-After")
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// handleStorageCDN serves a stored file by object ID, with Range requests.
// An unknown, malformed or expired ID gets the same 404. The stored type is
// served as uploaded, inert on this origin: nosniff and a sandbox policy, so
// an uploaded page cannot run script as the node.
func (s *Server) handleStorageCDN(w http.ResponseWriter, r *http.Request) {
	store := s.storageStore()
	if store == nil {
		writeStorageDisabled(w)
		return
	}
	file, obj, ok, err := store.OpenContent(r.PathValue("objectID"))
	if err != nil {
		s.storageInternalError(w, "ERR_INTERNAL", "download", err)
		return
	}
	if !ok {
		writeCodedError(w, http.StatusNotFound, "ERR_NOT_FOUND", "No file with this ID is stored here.")
		return
	}
	defer file.Close()
	h := w.Header()
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Content-Security-Policy", "sandbox")
	h.Set("Cache-Control", "public, max-age=60")
	h.Set("ETag", `"`+obj.Hash+`"`)
	mimeType := obj.MimeType
	if mimeType == "" {
		mimeType = "application/octet-stream"
	}
	h.Set("Content-Type", mimeType)
	counted := &countingResponseWriter{ResponseWriter: w}
	http.ServeContent(newCDNDeadlineWriter(counted), r, "", time.Unix(obj.Created, 0), file)
	// Only file bytes count: a 416 or a 304 body is not content served.
	if counted.n > 0 && (counted.status == http.StatusOK || counted.status == http.StatusPartialContent) {
		storageBytesServed.Add(uint64(counted.n))
	}
}

// countingResponseWriter counts body bytes written through it and keeps the
// status. ReadFrom keeps the underlying writer's fast path (sendfile) where
// there is one.
type countingResponseWriter struct {
	http.ResponseWriter
	n      int64
	status int
}

func (c *countingResponseWriter) Unwrap() http.ResponseWriter { return c.ResponseWriter }

func (c *countingResponseWriter) WriteHeader(status int) {
	if c.status == 0 {
		c.status = status
	}
	c.ResponseWriter.WriteHeader(status)
}

func (c *countingResponseWriter) Write(p []byte) (int, error) {
	if c.status == 0 {
		c.status = http.StatusOK
	}
	n, err := c.ResponseWriter.Write(p)
	c.n += int64(n)
	return n, err
}

func (c *countingResponseWriter) ReadFrom(src io.Reader) (int64, error) {
	if c.status == 0 {
		c.status = http.StatusOK
	}
	if from, ok := c.ResponseWriter.(io.ReaderFrom); ok {
		n, err := from.ReadFrom(src)
		c.n += n
		return n, err
	}
	return io.Copy(writerOnly{c}, src)
}

// writerOnly hides ReadFrom so io.Copy does not call back into it.
type writerOnly struct{ io.Writer }
