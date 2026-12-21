package sidecar

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"github.com/BSVanon/Anvil/internal/netguard"
	"github.com/BSVanon/Anvil/internal/sitesfile"
)

var errRegistry = errors.New("sidecar registry unavailable")

const (
	registryWarning = "ERR_SIDECAR_REGISTRY"
	secretsWarning  = "ERR_SIDECAR_SECRETS"
)

type service struct {
	entry      Entry
	blocked    bool
	status     HealthStatus
	generation context.Context
	retire     context.CancelFunc
}

type Registry struct {
	path      string
	logger    *slog.Logger
	secrets   *Secrets
	client    *http.Client
	transport *http.Transport
	control   *Control
	catalog   BindingCatalog
	bindings  atomic.Pointer[decisionBindings]

	mu       sync.RWMutex
	services map[string]*service
	inFlight map[string]int

	// Disk operations serialize independently of request admission and probes.
	disk          chan struct{}
	writeRegistry func(data []byte, check func() error) error
	stamp         fileStamp
	diskStamp     atomic.Pointer[fileStamp]
	warning       string
	pending       bool

	ctx    context.Context
	probes sync.WaitGroup
}

func New(dataDir string, logger *slog.Logger) *Registry {
	if logger == nil {
		logger = slog.Default()
	}
	options := netguard.Options{ResponseHeaderTimeout: -1}
	client := netguard.LoopbackClient(options)
	// Send the body as provided by the sidecar and do not synthesize
	// an Accept-Encoding request header outside the allowlist.
	transport := netguard.LoopbackTransport(options)
	transport.DisableCompression = true
	client.Transport = transport
	client.CheckRedirect = func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}
	path := filepath.Join(dataDir, "sidecars.json")
	return &Registry{
		path: path, logger: logger,
		secrets: NewSecrets(dataDir), client: client, transport: transport, disk: make(chan struct{}, 1),
		services: make(map[string]*service), inFlight: make(map[string]int),
		writeRegistry: func(data []byte, check func() error) error {
			return sitesfile.AtomicWriteFileChecked(path, data, 0600, -1, -1, check)
		},
	}
}

// Load replaces the registry with the on-disk snapshot. A rejected snapshot
// preserves accepted decision bindings and rejects unsupported bindings.
func (r *Registry) Load() error {
	return r.load(context.Background(), true)
}

func (r *Registry) lockDisk(ctx context.Context) error {
	select {
	case r.disk <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (r *Registry) load(ctx context.Context, force bool) error {
	if err := r.lockDisk(ctx); err != nil {
		return err
	}
	defer func() { <-r.disk }()
	// Keep the empty startup fast path, unless credentials need cleanup.
	if force && r.stamp == (fileStamp{}) && r.warning == "" && !r.pending {
		if _, err := os.Lstat(r.path); errors.Is(err, os.ErrNotExist) {
			if err := r.restoreDecisionBindings(); err != nil {
				return err
			}
			keys, err := r.secrets.read()
			intent, intentErr := readKeyIntent(r.path)
			if r.HasDecisionBindings() || (err == nil && len(keys) == 0 && intentErr == nil && intent.Name == "" && !r.secrets.hasRetirements()) {
				return nil
			}
		}
	}
	// A passive read needs an existing lock only. If secrets need repairs,
	// acquire a registry lock and read again before changing them.
	err := withSidecarLock(ctx, r.path, false, func(locked bool) error {
		return r.loadLocked(ctx, locked, force)
	})
	if errors.Is(err, errLockRequired) {
		err = withSidecarLock(ctx, r.path, true, func(locked bool) error {
			return r.loadLocked(ctx, locked, force)
		})
	}
	if errors.Is(err, errSidecarFile) {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return r.rejectDecisionReload(fileStamp{failed: true}, errRegistry)
	}
	return err
}

func (r *Registry) loadLocked(ctx context.Context, locked, force bool) error {
	entries, stamp, err := r.read()
	if !force && !r.pending && stamp == r.stamp && r.warning != secretsWarning {
		if _, err := os.Lstat(keyIntentPath(r.path)); errors.Is(err, os.ErrNotExist) && !r.secrets.hasRetirements() {
			return nil
		}
	}
	if err != nil {
		return r.rejectDecisionReload(stamp, err)
	}
	if err := r.guardMissingSnapshot(stamp); err != nil {
		return r.rejectDecisionReload(stamp, err)
	}
	blocked, resolvedIntent, err := r.reconcileMutation(ctx, entries, locked)
	if blocked != "" {
		if _, bindingErr := r.persistDecisionBindings(entries, false); bindingErr != nil {
			blocked = blockAllRegistrations
		}
		r.replaceUnavailable(entries, blocked)
		r.pending = true
		r.record(stamp, secretsWarning)
		return err
	}
	if errors.Is(err, errLockRequired) {
		return err
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return r.acceptDecisionReload(entries, stamp, resolvedIntent, err)
}

func (r *Registry) publishReload(entries []Entry, stamp fileStamp, code string) {
	// Keep the committed snapshot while a post-commit repair is pending.
	if code == "" {
		r.replace(entries)
		r.pending = false
	} else if !r.pending || stamp != r.stamp || code != secretsWarning {
		r.replace(nil)
		r.pending = false
	}
	r.record(stamp, code)
}

func (r *Registry) record(stamp fileStamp, code string) {
	if code != "" && (r.stamp != stamp || r.warning != code) {
		r.logger.Warn("sidecar configuration unavailable", "code", code)
	}
	r.stamp, r.warning = stamp, code
	r.diskStamp.Store(&stamp)
}

// List returns independent copies in name order.
func (r *Registry) List() []Entry {
	r.mu.RLock()
	defer r.mu.RUnlock()
	result := make([]Entry, 0, len(r.services))
	for _, svc := range r.services {
		result = append(result, cloneEntry(svc.entry))
	}
	sort.Slice(result, func(i, j int) bool { return result[i].Name < result[j].Name })
	return result
}

func (r *Registry) Get(name string) (Entry, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	if svc := r.services[name]; svc != nil {
		return cloneEntry(svc.entry), true
	}
	return Entry{}, false
}

func cloneEntry(entry Entry) Entry {
	entry.Methods = slices.Clone(entry.Methods)
	entry.Events = slices.Clone(entry.Events)
	entry.Scopes = slices.Clone(entry.Scopes)
	entry.LookupServices = slices.Clone(entry.LookupServices)
	entry.AdmissionTopics = slices.Clone(entry.AdmissionTopics)
	return entry
}

func (r *Registry) Add(entry Entry) error {
	return r.save(entry, true)
}

func (r *Registry) Set(entry Entry) error {
	return r.save(entry, false)
}

func (r *Registry) save(entry Entry, add bool) error {
	if err := entry.validate(); err != nil {
		return err
	}
	return r.mutate(entry.Name, add, true, func(entries []Entry, index int) ([]Entry, error) {
		if add {
			if index >= 0 {
				return nil, &entryRefusal{"sidecar name already configured"}
			}
			if len(entries) >= maxEntries {
				return nil, &entryRefusal{"sidecar registry is full"}
			}
		} else if index < 0 {
			return nil, &entryRefusal{"sidecar name not configured"}
		}
		nonce, err := randomHex(16)
		if err != nil {
			return nil, errRegistry
		}
		if add {
			entry.instance, entry.edit = nonce, ""
			entry.credentialBound = true
			return append(entries, toRegistryEntry(entry).entry()), nil
		}
		entry.instance, entry.edit = entries[index].instance, nonce
		entry.credentialBound = entries[index].credentialBound
		if entry.instance == "" {
			entry.instance = nonce
		}
		entry = toRegistryEntry(entry).entry()
		entries[index] = entry
		return entries, nil
	})
}

func (r *Registry) Remove(name string) error {
	return r.mutate(name, false, false, func(entries []Entry, index int) ([]Entry, error) {
		if index < 0 {
			return nil, &entryRefusal{"sidecar name not configured"}
		}
		return slices.Delete(entries, index, index+1), nil
	})
}

func (r *Registry) replace(entries []Entry) {
	r.replaceUnavailable(entries, "")
}

func (r *Registry) replaceUnavailable(entries []Entry, blocked string) {
	r.replaceServices(entries, blocked, false)
}

func (r *Registry) pauseUnconfirmed() {
	r.replaceServices(r.List(), blockAllRegistrations, true)
}

func (r *Registry) replaceServices(entries []Entry, blocked string, retainBindings bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	next := make(map[string]*service, len(entries))
	isBlocked := func(entry Entry) bool { return blocked == blockAllRegistrations || entry.Name == blocked }
	for _, entry := range entries {
		waiting := isBlocked(entry)
		if current := r.services[entry.Name]; current != nil && current.entry.revision == entry.revision && current.blocked == waiting {
			next[entry.Name] = current
			continue
		}
		generation, retire := context.WithCancel(context.Background())
		svc := &service{entry: cloneEntry(entry), blocked: waiting, generation: generation, retire: retire}
		if !waiting {
			r.startProbe(svc)
		}
		next[entry.Name] = svc
	}
	for name, svc := range r.services {
		if next[name] != svc {
			svc.retire()
		}
	}
	r.services = next
	r.publishBindings(entries, next, retainBindings)
	if r.control != nil {
		r.secrets.refreshIfChanged()
		r.control.reload(slices.DeleteFunc(slices.Clone(entries), isBlocked))
	}
}

// Run watches for registry edits and starts probes only for configured
// entries. Run once for the lifetime of the daemon.
func (r *Registry) Run(ctx context.Context) {
	r.mu.Lock()
	r.ctx = ctx
	for _, svc := range r.services {
		if !svc.blocked {
			r.startProbe(svc)
		}
	}
	r.mu.Unlock()
	defer func() {
		r.mu.Lock()
		r.ctx = nil
		r.mu.Unlock()
		r.probes.Wait()
		r.client.CloseIdleConnections()
	}()

	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			_ = r.load(ctx, false)
			if r.control != nil {
				r.mu.Lock()
				r.secrets.refreshIfChanged()
				r.control.mu.Lock()
				r.control.revokeScopedStreamsLocked()
				r.control.mu.Unlock()
				r.mu.Unlock()
				r.control.retryListener()
			}
		}
	}
}
