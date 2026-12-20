package sidecar

import (
	"context"
	"encoding/json"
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
)

var errRegistry = errors.New("sidecar registry unavailable")

const (
	registryWarning = "ERR_SIDECAR_REGISTRY"
	secretsWarning  = "ERR_SIDECAR_SECRETS"
)

type service struct {
	entry      Entry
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
	disk    chan struct{}
	stamp   fileStamp
	warning string
	pending bool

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
	return &Registry{
		path: filepath.Join(dataDir, "sidecars.json"), logger: logger,
		secrets: NewSecrets(dataDir), client: client, transport: transport, disk: make(chan struct{}, 1),
		services: make(map[string]*service), inFlight: make(map[string]int),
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
	// An absent startup snapshot needs no on-disk lock or reconciliation.
	if force && r.stamp == (fileStamp{}) && r.warning == "" && !r.pending {
		if _, err := os.Lstat(r.path); errors.Is(err, os.ErrNotExist) {
			return r.restoreDecisionBindings()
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
		return nil
	}
	if err != nil {
		return r.rejectDecisionReload(stamp, err)
	}
	if stamp == (fileStamp{}) && r.HasDecisionBindings() {
		return r.rejectDecisionReload(stamp, errRegistry)
	}
	err = r.secrets.reconcile(ctx, entries, locked)
	if errors.Is(err, errLockRequired) {
		return err
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return r.acceptDecisionReload(entries, stamp, err)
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
	return r.mutate(entry.Name, true, func(entries []Entry, index int) ([]Entry, error) {
		if add {
			if index >= 0 {
				return nil, errors.New("sidecar name already configured")
			}
			if len(entries) >= maxEntries {
				return nil, errors.New("sidecar registry is full")
			}
		} else if index < 0 {
			return nil, errors.New("sidecar name not configured")
		}
		nonce, err := randomHex(16)
		if err != nil {
			return nil, errRegistry
		}
		if add {
			entry.instance, entry.edit = nonce, ""
			return append(entries, toRegistryEntry(entry).entry()), nil
		}
		entry.instance, entry.edit = entries[index].instance, nonce
		entry = toRegistryEntry(entry).entry()
		entries[index] = entry
		return entries, nil
	})
}

func (r *Registry) Remove(name string) error {
	return r.mutate(name, false, func(entries []Entry, index int) ([]Entry, error) {
		if index < 0 {
			return nil, errors.New("sidecar name not configured")
		}
		return slices.Delete(entries, index, index+1), nil
	})
}

func (r *Registry) mutate(name string, validateSecrets bool, change func([]Entry, int) ([]Entry, error)) error {
	ctx := context.Background()
	r.disk <- struct{}{}
	defer func() { <-r.disk }()
	return withSidecarLock(ctx, r.path, true, func(bool) error {
		entries, _, err := r.read()
		if err != nil {
			return err
		}
		index := slices.IndexFunc(entries, func(e Entry) bool { return e.Name == name })
		entries, err = change(entries, index)
		if err != nil {
			return err
		}
		if !validateSecrets {
			return r.commit(entries, func(loaded []Entry) error {
				return r.secrets.reconcile(ctx, loaded, true)
			})
		}
		return withSidecarLock(ctx, r.secrets.path, true, func(bool) error {
			if _, err := r.secrets.read(); err != nil {
				return err
			}
			return r.commit(entries, r.secrets.reconcileLocked)
		})
	})
}

func (r *Registry) commit(entries []Entry, reconcile func([]Entry) error) error {
	if err := r.validateBindings(entries); err != nil {
		return err
	}
	if err := writeEntries(r.path, entries); err != nil {
		return errRegistry
	}
	loaded, stamp, err := r.read()
	if err != nil {
		// An external edit may have replaced the file after our rename.
		// Publish the commit and let the watcher process that edit.
		if _, err := r.persistDecisionBindings(entries); err != nil {
			return err
		}
		r.replace(entries)
		r.pending = true
		r.record(fileStamp{}, registryWarning)
		return nil
	}
	code := ""
	if err := reconcile(loaded); err != nil {
		code = secretsWarning
	}
	if _, err := r.persistDecisionBindings(loaded); err != nil {
		return err
	}
	r.replace(loaded)
	r.pending = code != ""
	r.record(stamp, code)
	return nil
}

func (r *Registry) read() ([]Entry, fileStamp, error) {
	stored := []json.RawMessage{}
	stamp, err := readJSON(r.path, &stored, false)
	if err != nil || stored == nil || len(stored) > maxEntries {
		return nil, stamp, errRegistry
	}
	entries := make([]Entry, 0, len(stored))
	names := make(map[string]bool, len(entries))
	for _, raw := range stored {
		var item registryEntry
		if err := json.Unmarshal(raw, &item); err != nil {
			return nil, stamp, registryEntryError(err)
		}
		entry := item.entry()
		err := entry.validate()
		if err != nil {
			return nil, stamp, registryEntryError(err)
		}
		if names[entry.Name] {
			return nil, stamp, errRegistry
		}
		names[entry.Name] = true
		entries = append(entries, entry)
	}
	return entries, stamp, r.validateBindings(entries)
}

func registryEntryError(err error) error {
	var bindingErr *BindingError
	if errors.As(err, &bindingErr) {
		return err
	}
	return errRegistry
}

func (r *Registry) replace(entries []Entry) {
	r.mu.Lock()
	defer r.mu.Unlock()
	next := make(map[string]*service, len(entries))
	for _, entry := range entries {
		if current := r.services[entry.Name]; current != nil && current.entry.revision == entry.revision {
			next[entry.Name] = current
			continue
		}
		generation, retire := context.WithCancel(context.Background())
		svc := &service{entry: cloneEntry(entry), generation: generation, retire: retire}
		r.startProbe(svc)
		next[entry.Name] = svc
	}
	for name, svc := range r.services {
		if next[name] != svc {
			svc.retire()
		}
	}
	r.services = next
	r.publishBindings(entries, next)
	if r.control != nil {
		r.secrets.refresh()
		r.control.reload(entries)
	}
}

// Run watches for registry edits and starts probes only for configured
// entries. Run once for the lifetime of the daemon.
func (r *Registry) Run(ctx context.Context) {
	r.mu.Lock()
	r.ctx = ctx
	for _, svc := range r.services {
		r.startProbe(svc)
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
