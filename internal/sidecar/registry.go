package sidecar

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"path/filepath"
	"slices"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"github.com/BSVanon/Anvil/internal/netguard"
)

var errRegistry = errors.New("sidecar registry unavailable")

type service struct {
	entry      Entry
	blocked    bool
	status     HealthStatus
	generation context.Context
	retire     context.CancelFunc
}

type Registry struct {
	path            string
	logger          *slog.Logger
	secrets         *Secrets
	client          *http.Client
	transport       *http.Transport
	control         *Control
	scopeHook       atomic.Pointer[scopeHook]
	journal         atomic.Pointer[Journal] // set with the control; read by event sources that predate it
	catalog         BindingCatalog
	bindings        atomic.Pointer[decisionBindings]
	envelopeOutages envelopeOutages
	// heldAllEnvelopes holds every data topic: the state failed to load and
	// its marker could not say which topics were bound.
	heldAllEnvelopes atomic.Bool

	mu       sync.RWMutex
	services map[string]*service
	inFlight map[string]int
	streams  streamSlots
	clients  clientLimits

	// Disk operations serialize independently of request admission and probes.
	disk          chan struct{}
	writeRegistry stateWrite
	stamp         fileStamp
	loadedState   atomic.Bool
	pending       bool
	stateFault    atomic.Pointer[string]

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
	path := filepath.Join(dataDir, legacyRegistryName)
	return &Registry{
		path: path, logger: logger,
		secrets: NewSecrets(dataDir), client: client, transport: transport, disk: make(chan struct{}, 1),
		services: make(map[string]*service), inFlight: make(map[string]int),
		writeRegistry: stateWriter(statePath(path), nil),
	}
}

// Load replaces the registry with the on-disk snapshot. A rejected snapshot
// preserves accepted decision bindings.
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
	entry.RequestHeaders = slices.Clone(entry.RequestHeaders)
	entry.ResponseHeaders = slices.Clone(entry.ResponseHeaders)
	entry.WebSocketOrigins = slices.Clone(entry.WebSocketOrigins)
	entry.Events = slices.Clone(entry.Events)
	entry.Scopes = slices.Clone(entry.Scopes)
	entry.LookupServices = slices.Clone(entry.LookupServices)
	entry.AdmissionTopics = slices.Clone(entry.AdmissionTopics)
	entry.EnvelopeTopics = slices.Clone(entry.EnvelopeTopics)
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
	r.replaceServices(entries, "", false, nil, false)
}

func (r *Registry) pauseUnconfirmed() {
	r.replaceServices(r.List(), blockAllRegistrations, true, nil, true)
}

func (r *Registry) replaceServices(entries []Entry, blocked string, retainBindings bool, keys map[string]credential, updateKeys bool) {
	if blocked != blockAllRegistrations {
		// A state fault blocks every registration with no entries to report:
		// that is no change of who holds a scope, so nothing is told, and the
		// recovery that restores the entries finds claims as they were.
		defer r.notifyScopeHolders(entries) // after the lock below is released
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if updateKeys {
		r.secrets.setSnapshot(keys)
	}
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
	r.clients.retain(next)
	r.publishBindings(entries, next, retainBindings)
	if r.control != nil {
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
				r.control.mu.Lock()
				r.control.revokeScopedStreamsLocked()
				r.control.mu.Unlock()
				r.mu.Unlock()
				r.control.retryListener()
			}
		}
	}
}
