package handles

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"sync/atomic"
	"time"

	"github.com/BSVanon/Anvil/internal/logquiet"
	"github.com/BSVanon/Anvil/internal/overlay/provenance"
	"github.com/BSVanon/Anvil/internal/overlay/storage"
	"github.com/BSVanon/Anvil/internal/spendwatch"
	"github.com/bsv-blockchain/go-sdk/auth/certificates"
	"github.com/bsv-blockchain/go-sdk/transaction"
)

type resolverHeaders interface {
	returnHeaders
	revocationHeaders
}

// Hooks provides deterministic observation points for resolver tests.
type Hooks struct {
	Now          func() time.Time
	WorkSelected func(Request, bool) // The bool indicates a join.
	BeforeReturn func(context.Context) error
}

type Config struct {
	Settings                    Settings
	BeginIdentityReadinessClaim func() func() bool
	Snapshots                   snapshotSource
	ReadFocus                   func(context.Context, DecisionSnapshot, string, *transaction.Outpoint, storage.FocusOptions) (storage.Focus, error)
	Headers                     resolverHeaders
	RevocationStore             *RevocationStore
	// NewWatcher shares the resolver's child budget with the watcher's walk permits.
	NewWatcher func(walkSlots chan struct{}) (RevocationWatcher, error)
	Spender    spendwatch.TransactionWithHeightSource
	Hooks      Hooks
}

type Resolver struct {
	cfg           Config
	work          *resolveWork
	revocations   revocationReader
	gate          returnGate
	encode        func(context.Context, certificates.VerifiableCertificate) ([]byte, error)
	privateRows   atomic.Uint64
	nonconforming atomic.Uint64
}

// DropCounts returns the cumulative counts of dropped private and nonconforming rows.
func (r *Resolver) DropCounts() (privateRows, nonconforming uint64) {
	return r.privateRows.Load(), r.nonconforming.Load()
}

func New(cfg Config) (*Resolver, error) {
	if err := cfg.Settings.Validate(); err != nil {
		return nil, err
	}
	if cfg.BeginIdentityReadinessClaim == nil || missingDependency(cfg.Snapshots) || cfg.ReadFocus == nil ||
		missingDependency(cfg.Headers) || cfg.NewWatcher == nil || missingDependency(cfg.Spender) {
		return nil, errors.New("handles: missing resolver dependency")
	}
	work := newResolveWork()
	watcher, err := cfg.NewWatcher(work.children)
	if err != nil {
		return nil, err
	}
	if missingDependency(watcher) {
		return nil, errors.New("handles: missing revocation watcher")
	}
	now := cfg.Hooks.Now
	if now == nil {
		now = time.Now
	}
	work.selected = cfg.Hooks.WorkSelected
	return &Resolver{
		cfg: cfg, work: work, encode: CertificateBytes,
		revocations: revocationReader{watcher: watcher, spender: cfg.Spender, headers: cfg.Headers, now: now, work: work, store: cfg.RevocationStore},
		gate:        returnGate{headers: cfg.Headers, snapshots: cfg.Snapshots, beforeReturn: cfg.Hooks.BeforeReturn, now: now, store: cfg.RevocationStore},
	}, nil
}

func missingDependency(dep any) bool {
	v := reflect.ValueOf(dep)
	switch v.Kind() {
	case reflect.Invalid:
		return true
	case reflect.Chan, reflect.Func, reflect.Map, reflect.Pointer, reflect.Slice:
		return v.IsNil()
	default:
		return false
	}
}

// Resolve shares the decision and checks its publication independently for each caller.
func (r *Resolver) Resolve(ctx context.Context, req Request) (Result, error) {
	age, err := req.Validate(r.cfg.Settings)
	if err != nil {
		return Result{}, err
	}
	if ctx.Err() != nil {
		return unavailable(ReasonTimeout), nil
	}
	release, reason := r.work.acquireWaiter()
	if reason != "" {
		return unavailable(reason), nil
	}
	defer release()

	run := func(fresh bool) Result {
		ctx, cancel := context.WithTimeout(logquiet.Detached(logquiet.With(ctx)), r.cfg.Settings.CheckTimeout)
		defer cancel()
		ctx = provenance.WithRequester(ctx, provenance.RequesterPublic)
		return r.decide(ctx, req, age, fresh)
	}
	flight, reason := r.work.startDecision(ctx, req, age, false, func() Result { return run(false) })
	if reason != "" {
		return unavailable(reason), nil
	}
	result := r.gate.await(ctx, r.work, req, age, flight, func() Result { return run(true) })
	if result.Binding != nil {
		binding := *result.Binding
		binding.Certificate = slices.Clone(binding.Certificate)
		result.Binding = &binding
		evidence := *result.Evidence.Revocation
		result.Evidence.Revocation = &evidence
	}
	return result, nil
}
