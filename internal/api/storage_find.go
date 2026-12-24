package api

import (
	"encoding/hex"
	"net/http"
	"strconv"

	"github.com/BSVanon/Anvil/internal/storage"
	"github.com/bsv-blockchain/go-bsv-middleware/pkg/middleware"
	sdkstorage "github.com/bsv-blockchain/go-sdk/storage"
)

// maxStorageListed bounds one GET /list or GET /admin/storage/files answer.
const maxStorageListed = 10000

// GET /find and GET /list are the reference storage server's BRC-31 reads,
// unpaid. A caller sees only their own uploads. They exist only when the node
// has a wallet to authenticate
// with, like the other BRC-31 routes.
func (s *Server) registerStorageReadRoutes(sub *http.ServeMux) {
	s.registerBRC31Route(sub, "GET /find", http.HandlerFunc(s.handleStorageFind))
	s.registerBRC31Route(sub, "GET /list", http.HandlerFunc(s.handleStorageList))
	s.registerBRC31Route(sub, "POST /upload", http.HandlerFunc(s.handleStorageUpload))
	s.registerBRC31Route(sub, "POST /renew", http.HandlerFunc(s.handleStorageRenew))
}

func (s *Server) mountStorageReadRoutes(wrapped http.Handler) {
	s.mux.Handle("/find", wrapped)
	s.mux.Handle("/list", wrapped)
	s.mux.Handle("/upload", wrapped)
	s.mux.Handle("/renew", wrapped)
}

// registerStorageReadsLegacy mounts the storage routes that need the BRC-31
// handshake on a node that cannot answer it: the handshake itself, GET /find,
// GET /list, POST /upload and POST /renew. Without it these paths fall through
// to the mux's bare 404, which carries no CORS headers, so a browser page
// reads a blocked request instead of an answer. They answer the preflight and
// then a fixed refusal: for the storage routes 404 ERR_STORAGE_DISABLED with
// storage off, as on a node with the handshake, or 503 ERR_BRC31_UNAVAILABLE
// with storage on; for the handshake, which other BRC-31 clients use too, 503
// ERR_BRC31_UNAVAILABLE in both states. They share the rate limiter the
// handshake-capable mount uses.
func (s *Server) registerStorageReadsLegacy() {
	refuse := brc31CORS(messageboxRateLimit(s.messageboxLimiter, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if s.storageStore() == nil {
			writeStorageDisabled(w)
			return
		}
		writeCodedError(w, http.StatusServiceUnavailable, "ERR_BRC31_UNAVAILABLE", "Storage requests need mutual authentication, which this node does not offer.")
	})))
	handshake := brc31CORS(messageboxRateLimit(s.messageboxLimiter, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeCodedError(w, http.StatusServiceUnavailable, "ERR_BRC31_UNAVAILABLE", "Mutual authentication is not offered by this node.")
	})))
	s.mux.Handle("/.well-known/auth", handshake)
	s.mux.Handle("/find", refuse)
	s.mux.Handle("/list", refuse)
	s.mux.Handle("/upload", refuse)
	s.mux.Handle("/renew", refuse)
}

// storageCaller returns the store and whose files the caller may read: their
// own identity. It writes the refusal.
func (s *Server) storageCaller(w http.ResponseWriter, r *http.Request) (*storage.Store, string, bool) {
	store := s.storageStore()
	if store == nil {
		writeStorageDisabled(w)
		return nil, "", false
	}
	identity, err := middleware.ShouldGetAuthenticatedIdentity(r.Context())
	if err != nil || identity == nil {
		writeCodedError(w, http.StatusUnauthorized, "ERR_BRC31_REQUIRED", "This route requires BRC-31 authentication.")
		return nil, "", false
	}
	return store, hex.EncodeToString(identity.Compressed()), true
}

// storageFindData is the reference server's /find data object.
type storageFindData struct {
	Name       string `json:"name"`
	Size       string `json:"size"`
	MimeType   string `json:"mimeType"`
	ExpiryTime int64  `json:"expiryTime"`
}

// storageListedUpload is the reference server's /list entry.
type storageListedUpload struct {
	UhrpURL    string `json:"uhrpUrl"`
	ExpiryTime int64  `json:"expiryTime"`
}

// handleStorageFind answers GET /find?uhrpUrl=: the caller's live file with
// that content, the one kept longest. name is the object ID, as the Go
// reference server answers.
func (s *Server) handleStorageFind(w http.ResponseWriter, r *http.Request) {
	store, uploader, ok := s.storageCaller(w, r)
	if !ok {
		return
	}
	uhrpURL := r.URL.Query().Get("uhrpUrl")
	if uhrpURL == "" {
		writeCodedError(w, http.StatusBadRequest, "ERR_NO_UHRP_URL", "You must provide a UHRP URL.")
		return
	}
	hash, err := sdkstorage.GetHashFromURL(uhrpURL)
	if err != nil {
		writeCodedError(w, http.StatusNotFound, "ERR_NOT_FOUND", "No file with this UHRP URL is stored here.")
		return
	}
	obj, found, err := store.FindByHash(hex.EncodeToString(hash), uploader)
	if err != nil {
		s.storageInternalError(w, "ERR_FIND", "find", err)
		return
	}
	if !found {
		writeCodedError(w, http.StatusNotFound, "ERR_NOT_FOUND", "No file with this UHRP URL is stored here.")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"status": "success", "data": storageFindData{
		Name: obj.ID, Size: strconv.FormatInt(obj.Size, 10), MimeType: obj.MimeType, ExpiryTime: obj.Expiry,
	}})
}

// handleStorageList answers GET /list with the caller's live uploads. The
// answer holds at most maxStorageListed entries; truncated (an addition to the
// reference shape, which stock clients ignore) says the list was cut.
func (s *Server) handleStorageList(w http.ResponseWriter, r *http.Request) {
	store, uploader, ok := s.storageCaller(w, r)
	if !ok {
		return
	}
	objects, truncated, err := store.List(uploader, false, maxStorageListed)
	if err != nil {
		s.storageInternalError(w, "ERR_LIST", "list", err)
		return
	}
	answer, err := storageListAnswer(objects, truncated)
	if err != nil {
		s.storageInternalError(w, "ERR_LIST", "list", err)
		return
	}
	writeJSON(w, http.StatusOK, answer)
}

// storageListAnswer is the GET /list body for a caller's live objects.
func storageListAnswer(objects []storage.Object, truncated bool) (map[string]any, error) {
	uploads := make([]storageListedUpload, 0, len(objects))
	for _, obj := range objects {
		uhrpURL, err := storageUHRPURL(obj.Hash)
		if err != nil {
			return nil, err
		}
		uploads = append(uploads, storageListedUpload{UhrpURL: uhrpURL, ExpiryTime: obj.Expiry})
	}
	return map[string]any{"status": "success", "uploads": uploads, "truncated": truncated}, nil
}

// storageUHRPURL is the go-sdk UHRP URL for a stored content hash.
func storageUHRPURL(hashHex string) (string, error) {
	hash, err := hex.DecodeString(hashHex)
	if err != nil {
		return "", err
	}
	return sdkstorage.GetURLForHash(hash)
}
