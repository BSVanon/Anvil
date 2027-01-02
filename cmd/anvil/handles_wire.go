package main

import (
	"context"
	"errors"
	"log/slog"
	"sync"

	"github.com/BSVanon/Anvil/internal/handles"
	"github.com/BSVanon/Anvil/internal/overlay/lookups"
	"github.com/BSVanon/Anvil/internal/overlay/provenance"
	"github.com/BSVanon/Anvil/internal/overlay/storage"
	"github.com/BSVanon/Anvil/internal/spendwatch"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/syndtr/goleveldb/leveldb"
	"github.com/syndtr/goleveldb/leveldb/iterator"
	"github.com/syndtr/goleveldb/leveldb/opt"
	"github.com/syndtr/goleveldb/leveldb/util"
)

type handleCandidatesReader func(context.Context, handles.Request) (handles.CandidateView, error)
type handleFocusReader func(context.Context, storage.FocusView, string, *transaction.Outpoint, storage.FocusOptions) (storage.Focus, error)

type handleResolverDeps struct {
	Settings         handles.Settings
	WatchConfig      *spendwatch.Config
	ChainBoundSource spendwatch.TransactionWithHeightSource
	WrapSpends       func(handles.RevocationWatcher) handles.RevocationWatcher
	WrapCandidates   func(handleCandidatesReader) handleCandidatesReader
	ReadFocus        handleFocusReader
	WrapRevocationDB func(handles.RevocationDB) handles.RevocationDB
	Hooks            handles.Hooks
}

// The watcher detaches shared walks. Restore the public requester on each
// tracking read while retaining the walk's quiet mark and cancellation.
type handleTrackingSource struct {
	source spendwatch.TransactionWithHeightSource
}

func (s handleTrackingSource) TransactionWithHeight(ctx context.Context, txid string) (*transaction.Transaction, uint32, error) {
	ctx = provenance.WithRequester(ctx, provenance.RequesterPublic)
	return s.source.TransactionWithHeight(ctx, txid)
}

func newHandleResolver(rt *nodeRuntime, deps handleResolverDeps) (*handles.Resolver, error) {
	if rt == nil || rt.cfg == nil || rt.headerStore == nil || rt.overlayDir == nil ||
		rt.identityLookup == nil || rt.messageBoxLookup == nil {
		return nil, errors.New("handles: missing node dependencies")
	}
	logger := slog.New(slog.DiscardHandler)
	watchCfg := spentWatchOptions(rt.cfg.Spent, logger)
	if rt.spends != nil {
		watchCfg.Providers = rt.spends.providers
	}
	if deps.WatchConfig != nil {
		watchCfg = *deps.WatchConfig
	}
	source := deps.ChainBoundSource
	if source == nil {
		if rt.spends == nil || rt.spends.source == nil {
			return nil, errors.New("handles: missing tracking source")
		}
		source = rt.spends.source
	}
	source = handleTrackingSource{source}
	bound := spendwatch.ChainBoundSource(source)
	watchCfg.Verifier = spendwatch.ScriptVerifier(bound, rt.headerStore)
	watchCfg.Source = spendwatch.ChainBoundCheckSource(source)
	watchCfg.Chain = rt.headerStore.TipRef
	watchCfg.Logger = logger

	rt.handleStore.once.Do(func() {
		var db handles.RevocationDB = rt.overlayDir.DB()
		if deps.WrapRevocationDB != nil {
			db = deps.WrapRevocationDB(db)
		}
		guard := &handleStoreDB{db: db}
		ctx, cancel := context.WithCancel(context.Background())
		rt.handleStore.store = handles.OpenRevocationStore(ctx, guard)
		rt.addCleanup(func() {
			cancel()
			guard.mu.Lock()
			guard.db = nil
			guard.mu.Unlock()
			guard.pending.Wait()
		})
	})

	readFocus := deps.ReadFocus
	if readFocus == nil {
		readFocus = func(_ context.Context, snap storage.FocusView, topic string, op *transaction.Outpoint, opts storage.FocusOptions) (storage.Focus, error) {
			return storage.ReadFocusView(snap, topic, op, opts)
		}
	}
	return handles.New(handles.Config{
		Settings:                    deps.Settings,
		BeginIdentityReadinessClaim: rt.identityLookup.BeginIdentityReadinessClaim,
		Snapshots: handleSnapshotSource{
			db: rt.overlayDir.DB(), identity: rt.identityLookup, adverts: rt.messageBoxLookup,
			wrapCandidates: deps.WrapCandidates,
		},
		ReadFocus: func(ctx context.Context, snap handles.DecisionSnapshot, topic string, op *transaction.Outpoint, opts storage.FocusOptions) (storage.Focus, error) {
			opts.Public = true
			return readFocus(provenance.WithRequester(ctx, provenance.RequesterPublic), snap.(*handleSnapshot).view, topic, op, opts)
		},
		Headers:         rt.headerStore,
		RevocationStore: rt.handleStore.store,
		Spender:         bound,
		Hooks:           deps.Hooks,
		NewWatcher: func(slots chan struct{}) (handles.RevocationWatcher, error) {
			watchCfg.WalkSlots = slots
			var watcher handles.RevocationWatcher = spendwatch.New(watchCfg)
			if deps.WrapSpends != nil {
				watcher = deps.WrapSpends(watcher)
			}
			return watcher, nil
		},
	})
}

type handleStoreOwner struct {
	once  sync.Once
	store *handles.RevocationStore
}

// Hold each operation through completion, including the lifetime of iterators.
// Shutdown cancels cleanup and drains access before the overlay DB closes.
type handleStoreDB struct {
	mu      sync.Mutex
	pending sync.WaitGroup
	db      handles.RevocationDB
}

func (d *handleStoreDB) begin() handles.RevocationDB {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.db != nil {
		d.pending.Add(1)
	}
	return d.db
}

func (d *handleStoreDB) Get(key []byte, opts *opt.ReadOptions) ([]byte, error) {
	db := d.begin()
	if db == nil {
		return nil, leveldb.ErrClosed
	}
	defer d.pending.Done()
	return db.Get(key, opts)
}

func (d *handleStoreDB) Write(batch *leveldb.Batch, opts *opt.WriteOptions) error {
	db := d.begin()
	if db == nil {
		return leveldb.ErrClosed
	}
	defer d.pending.Done()
	return db.Write(batch, opts)
}

func (d *handleStoreDB) NewIterator(r *util.Range, opts *opt.ReadOptions) iterator.Iterator {
	db := d.begin()
	if db == nil {
		return iterator.NewEmptyIterator(leveldb.ErrClosed)
	}
	iter := db.NewIterator(r, opts)
	return handleStoreIterator{Iterator: iter, release: sync.OnceFunc(func() {
		iter.Release()
		d.pending.Done()
	})}
}

type handleStoreIterator struct {
	iterator.Iterator
	release func()
}

func (i handleStoreIterator) Release() { i.release() }

type handleSnapshotSource struct {
	db             *leveldb.DB
	identity       *lookups.IdentityLookupService
	adverts        *lookups.MessageBoxLookupService
	wrapCandidates func(handleCandidatesReader) handleCandidatesReader
}

func (s handleSnapshotSource) GetSnapshot() (handles.DecisionSnapshot, error) {
	view, err := s.db.GetSnapshot()
	if err != nil {
		return nil, err
	}
	snap := &handleSnapshot{view: view, adverts: s.adverts}
	snap.candidates = func(ctx context.Context, req handles.Request) (handles.CandidateView, error) {
		page, err := s.identity.ExactHandleCandidatesAt(ctx, view, req.Certifier, string(req.Domain), string(req.Handle), handles.MaxCandidateRows)
		if err != nil {
			return handles.CandidateView{}, err
		}
		result := handles.CandidateView{Overflow: page.Overflow, Incomplete: page.Incomplete, Truncated: page.Truncated}
		for _, row := range page.Rows {
			result.Rows = append(result.Rows, handles.CandidateRow(row))
		}
		return result, nil
	}
	if s.wrapCandidates != nil {
		snap.candidates = s.wrapCandidates(snap.candidates)
	}
	return snap, nil
}

type handleSnapshot struct {
	view       *leveldb.Snapshot
	adverts    *lookups.MessageBoxLookupService
	candidates handleCandidatesReader
}

func (s *handleSnapshot) Get(key []byte, opts *opt.ReadOptions) ([]byte, error) {
	return s.view.Get(key, opts)
}

func (s *handleSnapshot) Candidates(ctx context.Context, req handles.Request) (handles.CandidateView, error) {
	return s.candidates(provenance.WithRequester(ctx, provenance.RequesterPublic), req)
}

func (s *handleSnapshot) SelectAdvert(ctx context.Context, subject string) (handles.AdvertChoice, error) {
	if err := ctx.Err(); err != nil {
		return handles.AdvertChoice{}, err
	}
	// PublicAdvertsAt and PublicAdmissionSeq are public-only snapshot reads.
	page, err := s.adverts.PublicAdvertsAt(s.view, subject, 32, 256, 1024)
	if errors.Is(err, lookups.ErrPublicAdvertIndexNotReady) {
		return handles.AdvertChoice{NotReady: true}, nil
	}
	if err != nil {
		return handles.AdvertChoice{}, err
	}
	if page.Truncated {
		return handles.AdvertChoice{Truncated: true}, nil
	}
	for _, advert := range page.Adverts {
		if host, ok := handles.SelectMessageBoxHost([]string{advert.Host}); ok {
			return handles.AdvertChoice{Outpoint: *advert.Outpoint, Host: host}, nil
		}
	}
	return handles.AdvertChoice{}, nil
}

func (s *handleSnapshot) PublicAdmissionSeq(topic string) (uint64, error) {
	return storage.PublicAdmissionSeq(s.view, topic)
}

func (s *handleSnapshot) Release() { s.view.Release() }
