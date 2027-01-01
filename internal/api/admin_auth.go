package api

import (
	"context"
	"encoding/hex"
	"net/http"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/BSVanon/Anvil/internal/config/settings"
	"github.com/BSVanon/Anvil/internal/doctor"
	"github.com/BSVanon/Anvil/internal/gateway"
	"github.com/BSVanon/Anvil/internal/goodneighbour"
	"github.com/BSVanon/Anvil/internal/overlay/declared/operations"
	"github.com/BSVanon/Anvil/internal/overlay/health"
	"github.com/BSVanon/Anvil/internal/sitesfile"
	"github.com/bsv-blockchain/go-bsv-middleware/pkg/middleware"
)

// AdminConfig supplies read-only runtime state and the shared settings/site
// writers used by the operator API. Its zero value still exposes token-only
// node status, but mutations that lack a provider return unavailable.
type AdminConfig struct {
	Settings              *settings.Store
	RestartNeededKeys     func() []string
	MeshClosureSource     settings.Source // controlling mesh setting in the loaded startup config
	SettingsOverlayFile   string
	Mode                  string
	Warnings              []string
	OperatorKeys          []string
	RootSitesFile         string
	OperatorSitesFile     string
	RegistrationSitesFile string
	SiteLimitsFile        string
	SiteDNSLookup         SiteDNSLookup // nil uses netguard's system resolver
	GatewayAPIHost        string
	UpgradeStatus         func() (any, error)
	UpgradePatch          func(*bool, *int64) (any, error)
	Restart               func()
	TxFolder              string
	DataDir               string
	TxFolderMaxBytes      int64
	TxFolderMinFreeBytes  int64
	TopicDir              string
	TopicReserved         []string
	TopicBoot             operations.State
	TopicHealth           *health.Registry
	TopicCompletion       interface {
		BeginCompletionSnapshot(...string) func() (count int, readable, current bool)
		OwedCount(...string) int
	}
	TopicQuotaWarnPercent int
	StoredBEEFUnreadable  func() int // distinct stored BEEF records a read found undecodable; nil while overlay storage is off
	UHRPLegacySubmits     func() int // current submits that admitted a legacy UHRP advert since start; nil while the overlay is off
	TopicsEnabled         bool

	RepairOverlayCompletion func(context.Context) error

	AdvertRetentionBootError bool

	// IdentityEvidenceState supplies the in-memory latch state for public status.
	IdentityEvidenceState func() string
	IdentityIndexReady    func() bool

	TopicRuleDeclared    map[string]string // api.app_payments.topic_rule_signers, applied at boot
	Doctor               doctor.Inputs
	NodePostDoctor       func() []doctor.Result
	OpsDoctor            func() []doctor.Result // the [ops] heartbeat and alert webhook rows; nil rows while unset
	WatchDoctor          func() []doctor.Result // operator-only watched-site snapshot
	Watch                func() AdminWatch
	AlertTest            AlertTestConfig // POST /admin/alerts/test senders; a nil sender means that target is not set
	PeerWatchWanted      bool            // ops.watch_peers names a peer other than this node; with no mesh the row is skipped
	DoctorDefaultPrice   int
	DoctorEndpointPrices map[string]int
	WalletSpenders       func() []string
	WalletUnconfirmed    func(context.Context, map[string]uint64) (uint64, error)
	WalletRepair         func() (outstanding, terminal int64, enabled bool) // admin_doctor_wallet_repair.go
	DoctorLocalResults   func(context.Context) []doctor.Result
	DoctorRefresh        func() []doctor.Result
	RootObservation      RootObservationReader // this node's root observation file; nil reads none
	GoodNeighbour        func() goodneighbour.Snapshot
	FederationAdvert     func() AdvertDoctorState
	Advertisements       *AdminAdvertisements

	// Settings self-restart (node.settings_restart_hour); see admin_selfrestart.go.
	SettingsRestartHour *int             // the boot value; later changes arrive through the overlay poll
	UpgradeInProgress   func() bool      // true while a root upgrade holds the upgrade lock; nil means none
	Now                 func() time.Time // clock; nil uses time.Now
	StartedAt           time.Time        // when this daemon process started; zero means when the API was built
}

type operatorKeySnapshot struct {
	set  map[string]struct{}
	keys []string
}

type adminState struct {
	cfg                    AdminConfig
	trustProxy             bool
	siteDNS                *siteDNSCache
	startupMeshSources     map[string]settings.Source
	operatorKeys           atomic.Pointer[operatorKeySnapshot]
	restartPending         atomic.Bool
	selfRestart            selfRestartState
	adminMu                sync.Mutex
	alertTest              alertTestLimiter
	warningsMu             sync.RWMutex
	configWarnings         []string
	runtimeWarnings        []string
	overlayWarning         string
	overlayState           adminOverlayState
	overlayKnown           bool
	beforeAdminMu          func(*http.Request)
	beforeAdvertLock       func()
	txWriteSlot            chan struct{}
	beforeTxReauth         func(*http.Request)
	beforeTxStop           func(*http.Request)
	txSyncDir              func(string) error
	reloadMu               sync.RWMutex
	siteReload             func()
	pinStatus              func(context.Context, sitesfile.Entry) (string, string)
	doctorMu               sync.RWMutex
	doctorHosts            func() []string
	doctorCertState        doctor.CertificateStateFunc
	doctorTXTLookup        func(context.Context, string) bool
	doctorScopeTruncations func() []gateway.ScopeTruncation
}

func newAdminState(cfg AdminConfig, trustProxy bool) *adminState {
	cfg.Warnings = append([]string(nil), cfg.Warnings...)
	if cfg.Doctor.DNSCache == nil {
		cfg.Doctor.DNSCache = doctor.NewDNSCache()
	}
	if cfg.Doctor.CertificateCache == nil {
		cfg.Doctor.CertificateCache = doctor.NewCertificateCache()
	}
	if cfg.Doctor.ExternalCache == nil {
		cfg.Doctor.ExternalCache = doctor.NewExternalCache()
	}
	a := &adminState{
		trustProxy: trustProxy,
		cfg:        cfg, configWarnings: append([]string(nil), cfg.Warnings...),
		siteDNS:     newSiteDNSCache(cfg.SiteDNSLookup),
		txWriteSlot: make(chan struct{}, 1),
	}
	if cfg.MeshClosureSource == "" && cfg.Settings != nil {
		// Capture sources for callers that provide settings without a loaded config.
		entries, _ := cfg.Settings.Show()
		a.startupMeshSources = make(map[string]settings.Source, 2)
		for _, entry := range entries {
			if entry.Key == "mesh.closed" || entry.Key == "mesh.allowed_peers" {
				a.startupMeshSources[entry.Key] = entry.Source
			}
		}
	}
	a.replaceOperatorKeys(cfg.OperatorKeys)
	a.selfRestart.init(cfg)
	return a
}

func (a *adminState) replaceOperatorKeys(keys []string) {
	snapshot := &operatorKeySnapshot{set: make(map[string]struct{}, len(keys)), keys: make([]string, 0, len(keys))}
	for _, raw := range keys {
		key := strings.ToLower(strings.TrimSpace(raw))
		if key == "" {
			continue
		}
		if _, duplicate := snapshot.set[key]; duplicate {
			continue
		}
		snapshot.set[key] = struct{}{}
		snapshot.keys = append(snapshot.keys, key)
	}
	sort.Strings(snapshot.keys)
	a.operatorKeys.Store(snapshot)
}

func (a *adminState) keys() []string {
	snapshot := a.operatorKeys.Load()
	if snapshot == nil {
		return nil
	}
	return append([]string{}, snapshot.keys...)
}

func (a *adminState) hasKey(key string) bool {
	snapshot := a.operatorKeys.Load()
	if snapshot == nil {
		return false
	}
	_, ok := snapshot.set[strings.ToLower(key)]
	return ok
}

// requireOperator accepts either the existing shared operator token or a
// BRC-31 identity in the current atomic key snapshot. Authentication failures
// reveal no node state: absent credentials are 401 and a valid but unlisted
// BRC-31 identity is 403.
func (s *Server) requireOperator(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if s.operatorAuthorized(r) {
			next.ServeHTTP(w, r)
			return
		}
		identity, err := middleware.ShouldGetAuthenticatedIdentity(r.Context())
		if err == nil && identity != nil {
			if s.admin.hasKey(hex.EncodeToString(identity.Compressed())) {
				next.ServeHTTP(w, r)
				return
			}
			writeError(w, http.StatusForbidden, "forbidden")
			return
		}
		writeError(w, http.StatusUnauthorized, "authentication required")
	})
}

func (s *Server) operatorAuthorized(r *http.Request) bool {
	if s.operatorTokenValid(r) || scopedAdminCall(r) {
		return true
	}
	identity, err := middleware.ShouldGetAuthenticatedIdentity(r.Context())
	return err == nil && identity != nil && s.admin.hasKey(hex.EncodeToString(identity.Compressed()))
}

// lockAdminMutation is the linearization gate for every mutating admin
// request. Callers must read request bodies before entering it and must unlock
// before writing a response or calling a runtime provider.
func (s *Server) lockAdminMutation(w http.ResponseWriter, r *http.Request) bool {
	if hook := s.admin.beforeAdminMu; hook != nil {
		hook(r)
	}
	s.admin.adminMu.Lock()
	if s.operatorAuthorized(r) {
		return true
	}
	s.admin.adminMu.Unlock()
	writeError(w, http.StatusForbidden, "forbidden")
	return false
}

func (s *Server) registerAdminLegacy() {
	legacy := s.requireOperator(s.adminMux)
	handler := brc31CORS(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if hasScopedCall(r) {
			s.adminMux.ServeHTTP(w, r)
			return
		}
		legacy.ServeHTTP(w, r)
	}))
	s.mux.Handle("/admin", handler)
	s.mux.Handle("/admin/", handler)
}

// SetAdminSiteReload connects successful operator site writes to the live
// gateway allowlist. It is safe to call after the API starts.
func (s *Server) SetAdminSiteReload(reload func()) {
	s.admin.reloadMu.Lock()
	s.admin.siteReload = reload
	s.admin.reloadMu.Unlock()
}

func (s *Server) reloadAdminSites() {
	s.admin.reloadMu.RLock()
	reload := s.admin.siteReload
	s.admin.reloadMu.RUnlock()
	if reload != nil {
		reload()
	}
}

// SetAdminSitePinStatus connects the gateway tracker to site-list reporting.
func (s *Server) SetAdminSitePinStatus(fn func(context.Context, sitesfile.Entry) (string, string)) {
	s.admin.reloadMu.Lock()
	s.admin.pinStatus = fn
	s.admin.reloadMu.Unlock()
}
