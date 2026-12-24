package api

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	filestorage "github.com/BSVanon/Anvil/internal/storage"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-sdk/overlay"
)

// gatedMintKey marks the contexts whose advert mint a mintBlock holds; the
// store's own reconciliation runs on its own context and passes straight on.
type gatedMintKey struct{}

// mintBlock holds a marked advert mint in the wallet until it is released, or
// until its context ends, which it then returns, as a real wallet does.
type mintBlock struct {
	entered chan context.Context
	release chan struct{}
	once    sync.Once
	refuse  atomic.Bool
}

// open releases the held mints; it is safe to call more than once, so a
// failing test can defer it ahead of closing its server.
func (b *mintBlock) open() { b.once.Do(func() { close(b.release) }) }

func blockMints(f *storageUploadFixture) *mintBlock {
	b := &mintBlock{entered: make(chan context.Context, 4), release: make(chan struct{})}
	gate := storageMintGate(func(ctx context.Context) error {
		if ctx.Value(gatedMintKey{}) == nil {
			return nil
		}
		b.entered <- ctx
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-b.release:
		}
		if b.refuse.Load() {
			return errors.New("wallet refused the advert")
		}
		return nil
	})
	f.wallet.mintGate.Store(&gate)
	return b
}

func (b *mintBlock) waitEntered(t *testing.T) context.Context {
	t.Helper()
	select {
	case ctx := <-b.entered:
		return ctx
	case <-time.After(10 * time.Second):
		t.Fatal("the advert mint never reached the wallet")
		return nil
	}
}

// gatedHandler marks every request's context for the mint gate.
func gatedHandler(f *storageUploadFixture) http.Handler {
	next := f.srv.Handler()
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), gatedMintKey{}, true)))
	})
}

// waitAdvertised waits until the object has its advert, running the store's
// reconciliation each time round, and returns the object.
func waitAdvertised(t *testing.T, store *filestorage.Store, advertiser *filestorage.Advertiser, id string) filestorage.Object {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		obj, found, err := store.Get(id)
		if err != nil || !found {
			t.Fatalf("the committed object is gone: found=%v err=%v", found, err)
		}
		if obj.AdvertOutpoint != "" {
			return obj
		}
		if time.Now().After(deadline) {
			t.Fatalf("the object was never advertised: %+v", obj)
		}
		if _, err := store.RetryAdvertisements(context.Background(), advertiser); err != nil {
			t.Logf("reconciliation: %v", err)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// A client that disconnects while the wallet mints the advert of its
// committed upload does not cancel the mint: the advert runs on a context the
// node owns, bounded by storagePutFinalizeTimeout, so the file and its used
// authorization stay together and the reconciliation finds the object.
func TestStoragePutDisconnectDuringMintKeepsCommittedUpload(t *testing.T) {
	f := newStorageUploadFixture(t)
	block := blockMints(f)
	data := bytes.Repeat([]byte("disconnect"), 100)
	query := uploadQuery(t, f, data)
	values, _ := url.ParseQuery(query)
	id := values.Get("objectID")

	ts := httptest.NewServer(gatedHandler(f))
	defer ts.Close()
	defer block.open() // a failure below must not leave the handler held in the mint
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, ts.URL+"/put?"+query, bytes.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		if resp, err := ts.Client().Do(req); err == nil {
			resp.Body.Close()
		}
	}()
	started := time.Now()
	mintCtx := block.waitEntered(t)
	cancel()
	<-done
	select {
	case <-mintCtx.Done():
		t.Fatalf("the client's disconnect ended the advert mint: %v", mintCtx.Err())
	case <-time.After(500 * time.Millisecond):
	}
	// The bound is written here, not read from the production constant, so
	// changing it fails this test until the test changes too.
	const wantBound = 2 * time.Minute
	deadline, bounded := mintCtx.Deadline()
	if !bounded || deadline.Before(started.Add(wantBound)) || deadline.After(time.Now().Add(wantBound)) {
		t.Fatalf("mint deadline %v (set %v), want %v from the commit", deadline, bounded, wantBound)
	}
	if _, found, err := f.store.Get(id); err != nil || !found {
		t.Fatalf("the committed upload is gone after the disconnect: found=%v err=%v", found, err)
	}
	block.open()
	state := f.srv.storageInstalled()
	waitAdvertised(t, f.store, state.advertiser, id)
	if found, err := f.store.RetryAdvertisements(context.Background(), state.advertiser); err != nil || !found {
		t.Fatalf("reconciliation = %v, %v; want it to see the kept object", found, err)
	}
}

// A mint cut by its context, past its deadline or cancelled, may have reached
// the wallet: the store keeps the object (keep=true) and the advert
// reconciliation advertises it later.
func TestStorageMintCutByItsContextKeepsTheObject(t *testing.T) {
	for _, tc := range []struct {
		name string
		want error
		ctx  func() (context.Context, context.CancelFunc)
	}{
		{"deadline", context.DeadlineExceeded, func() (context.Context, context.CancelFunc) {
			return context.WithTimeout(context.Background(), 100*time.Millisecond)
		}},
		{"cancelled", context.Canceled, func() (context.Context, context.CancelFunc) {
			return context.WithCancel(context.Background())
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newStorageUploadFixture(t)
			block := blockMints(f)
			// A store with no advertiser installed, so no background pass races
			// the call under test.
			store, _ := newStorageTestStore(t, nil)
			advertiser := filestorage.NewAdvertiser(f.wallet, "https://storage.invalid", func(ctx context.Context, tagged overlay.TaggedBEEF) error {
				_, err := f.eng.Submit(ctx, tagged, engine.SubmitModeHistorical, nil)
				return err
			})
			obj := putStorageFile(t, store, f.opHex, "text/plain", []byte("cut "+tc.name), 60)
			ctx, cancel := tc.ctx()
			defer cancel()
			ctx = context.WithValue(ctx, gatedMintKey{}, true)
			go func() {
				select {
				case <-block.entered:
					if tc.want == context.Canceled {
						cancel()
					}
				case <-time.After(10 * time.Second):
				}
			}()
			keep, err := store.AdvertiseObject(ctx, advertiser, obj.ID)
			if !errors.Is(err, tc.want) || !keep {
				t.Fatalf("AdvertiseObject = keep %v, %v; want keep after %v", keep, err, tc.want)
			}
			block.open()
			waitAdvertised(t, store, advertiser, obj.ID)
		})
	}
}

// A definitive wallet refusal, given while the call is live, still deletes
// the committed upload, as before.
func TestStoragePutDefinitiveMintRefusalDeletesUpload(t *testing.T) {
	f := newStorageUploadFixture(t)
	block := blockMints(f)
	block.refuse.Store(true)
	block.open()
	data := bytes.Repeat([]byte("refused"), 100)
	query := uploadQuery(t, f, data)
	req := httptest.NewRequest(http.MethodPut, "/put?"+query, bytes.NewReader(data))
	req.Header.Set("Content-Type", "application/octet-stream")
	w := httptest.NewRecorder()
	gatedHandler(f).ServeHTTP(w, req)
	if w.Code != http.StatusInternalServerError {
		t.Fatalf("PUT = %d %s, want 500", w.Code, w.Body.String())
	}
	if state := f.store.Status(); state.FileCount != 0 || state.Used != 0 || state.PendingAdverts != 0 {
		t.Fatalf("a refused advert kept the upload: %+v", state)
	}
}
