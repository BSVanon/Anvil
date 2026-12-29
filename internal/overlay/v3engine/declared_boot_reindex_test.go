package v3engine

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/overlay/declared"
	declaredlookup "github.com/BSVanon/Anvil/internal/overlay/declared/lookup"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-sdk/overlay"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/syndtr/goleveldb/leveldb"
)

type bootExtractor struct {
	declaredlookup.Extractor
	block func()
}

func (e bootExtractor) Extract(ctx context.Context, tx *transaction.Transaction, vout uint32) (declared.Captures, bool, error) {
	e.block()
	return e.Extractor.Extract(ctx, tx, vout)
}

func TestBootWaitsForDeclaredRebuildBeforeAdmission(t *testing.T) {
	var cfg Config
	fixture := newStallingEngineQuota(t, nil, 0, func(config *Config) { cfg = *config })
	offer := newCommitFixture(t)
	admitOffer(t, fixture.eng, offer)
	loaded, refused := declared.LoadDir(cfg.DeclaredDir, ReservedTopicNames())
	if len(refused) != 0 || len(loaded) != 1 {
		t.Fatalf("installed declarations: %d loaded, %d refused", len(loaded), len(refused))
	}
	namespace := DeclaredNamespace(commitDeclaredTopic, loaded[0].Fingerprint)
	if err := cfg.LookupDB.Delete(declaredlookup.CompletionMarkerKey(namespace), nil); err != nil {
		t.Fatal(err)
	}
	cfg.OnDeclaredLoad = nil
	entered, release := make(chan struct{}), make(chan struct{})
	var releaseOnce, extractOnce sync.Once
	unblock := func() { releaseOnce.Do(func() { close(release) }) }
	oldConstructor := newDeclaredLookup
	newDeclaredLookup = func(d *declared.Declaration, db *leveldb.DB, e declaredlookup.Extractor, opts declaredlookup.Options) (*declaredlookup.LookupService, error) {
		return oldConstructor(d, db, bootExtractor{Extractor: e, block: func() {
			extractOnce.Do(func() {
				close(entered)
				<-release
			})
		}}, opts)
	}
	type bootResult struct {
		engine *engine.Engine
		err    error
	}
	booted := make(chan bootResult, 1)
	exited := make(chan struct{})
	go func() {
		defer close(exited)
		eng, err := New(&cfg)
		booted <- bootResult{eng, err}
	}()
	defer func() {
		unblock()
		<-exited
		newDeclaredLookup = oldConstructor
	}()
	select {
	case <-entered:
	case result := <-booted:
		t.Fatalf("engine became available for admission without rebuilding: %v", result.err)
	case <-time.After(10 * time.Second):
		t.Fatal("engine did not reach the rebuild")
	}
	select {
	case <-booted:
		t.Fatal("engine became available for admission while the extractor was blocked")
	case <-time.After(100 * time.Millisecond):
	}

	unblock()
	result := <-booted
	if result.err != nil {
		t.Fatal(result.err)
	}
	steak, err := Submit(t.Context(), result.engine, overlay.TaggedBEEF{
		Beef: offer.spendBEEF, Topics: []string{commitDeclaredTopic},
	}, engine.SubmitModeCurrent, nil)
	if err != nil {
		t.Fatal(err)
	}
	if admission := steak[commitDeclaredTopic]; admission == nil || len(admission.OutputsToAdmit) != 1 {
		t.Fatalf("submit after boot: %+v", admission)
	}
}
