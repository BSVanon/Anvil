package api

import (
	"net/http"
	"strings"
	"sync/atomic"

	"github.com/BSVanon/Anvil/internal/counters"
	"github.com/BSVanon/Anvil/internal/storage"
)

// Storage host (internal/storage): files kept on this node's disk for a
// retention period, content-addressed and served by random object IDs.
// Nothing here crosses the mesh.
//
// Routes:
//
//	POST /quote              public, no login, no payment (storage_routes.go)
//	PUT /put                 HMAC-authorized streaming upload (storage_upload.go)
//	GET /cdn/{objectID}      public download with Range requests (storage_routes.go)
//	GET /find, GET /list     BRC-31, unpaid (storage_find.go)
//	POST /upload, /renew     BRC-31, authorized identity only (storage_upload.go)
//	GET /admin/storage       authorized capacity read (storage_admin.go)
//	GET /admin/storage/files  operator list of every file (storage_admin.go)

// storageState is what SetStorage installs.
type storageState struct {
	store             *storage.Store // nil when storage is off
	opts              storage.Options
	pricer            storage.RatePricer
	advertiser        *storage.Advertiser
	draining          atomic.Bool
	disabledWithFiles bool
}

// storageSlot holds the installed storage state.
type storageSlot struct{ p atomic.Pointer[storageState] }

// storageBytesServed counts content bytes sent by GET /cdn, totals only.
var storageBytesServed = counters.Register(counters.Spec{
	Name: "storage_bytes_served", Public: true,
	Help: "storage content bytes served by GET /cdn downloads",
})

// SetStorage installs the storage host. A nil store turns the storage routes
// off: they answer ERR_STORAGE_DISABLED. opts are the configured settings,
// which GET /admin/storage reports with storage off as well. The caller keeps
// ownership of the store and closes it after the server stops.
func (s *Server) SetStorage(store *storage.Store, opts storage.Options) {
	state := &storageState{store: store, opts: opts}
	state.draining.Store(opts.Draining)
	if store != nil {
		state.opts = store.Options()
		s.paidResults.restoreUploads(store)
		state.disabledWithFiles = !opts.Enabled && store.FileCount() > 0
		state.pricer = storage.RatePricer{PerGBMonth: state.opts.PricePerGBMonthSats, Floor: storage.AdvertFeeFloor(strings.TrimRight(s.publicURL, "/"))}
		// Listing is set before the advertiser wakes the retry pass, so a
		// node that does not list never mints at boot.
		store.SetListing(!s.storageUnlisted)
		if s.nodeWallet != nil && s.storageSubmit != nil && storage.ValidatePublicURL(s.publicURL) == nil {
			state.advertiser = storage.NewAdvertiser(s.nodeWallet, s.publicURL, s.storageSubmit)
			store.SetAdvertiser(state.advertiser)
		}
	}
	s.storage.p.Store(state)
}

// storageInstalled returns the installed state; a server that never had
// SetStorage called has storage off with no settings.
func (s *Server) storageInstalled() *storageState {
	if state := s.storage.p.Load(); state != nil {
		return state
	}
	return &storageState{}
}

func (s *Server) storageStore() *storage.Store {
	state := s.storageInstalled()
	if !state.active() {
		return nil
	}
	return state.store
}

func writeStorageDisabled(w http.ResponseWriter) {
	writeCodedError(w, http.StatusNotFound, "ERR_STORAGE_DISABLED", "Storage is not enabled on this node.")
}

func init() {
	RegisterService(ServiceDef{
		Name: "storage", Key: "storage.enabled", Public: true,
		Summary:  "storage host: canonical quote, upload, download, find, list and renew routes",
		On:       func(e *FeatureEnv) bool { return e.Srv.storageStore() != nil && !e.Srv.storageDraining() },
		Draining: func(e *FeatureEnv) bool { return e.Srv.storageDraining() },
		Detail: func(e *FeatureEnv) map[string]any {
			detail := map[string]any{"quote": "POST /quote", "download": "GET /cdn/{objectID}"}
			if e.Srv.messageboxBRC31 {
				// Upload and renew need the BRC-31 handshake; a node that cannot
				// answer it does not list them.
				detail["upload"], detail["renew"] = "POST /upload", "POST /renew"
			}
			if e.Srv.storageDraining() {
				detail = map[string]any{"download": "GET /cdn/{objectID}"}
			}
			if store := e.Srv.storageStore(); store != nil && !e.Srv.storageDraining() {
				o := store.Options()
				detail["max_object_bytes"] = o.MaxObjectBytes
				detail["min_retention_minutes"] = o.MinRetentionMinutes
				detail["max_retention_minutes"] = o.MaxRetentionMinutes
				detail["price_per_gb_month_sats"] = o.PricePerGBMonthSats
			}
			if e.Srv.messageboxBRC31 {
				detail["find"] = "GET /find"
				detail["list"] = "GET /list"
			}
			return detail
		},
	})
}
