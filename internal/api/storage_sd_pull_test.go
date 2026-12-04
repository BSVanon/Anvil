package api

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/BSVanon/Anvil/internal/netguard"
	filestorage "github.com/BSVanon/Anvil/internal/storage"
)

func pullResponse(status int, body []byte, length int64) *http.Response {
	return &http.Response{
		StatusCode: status, Header: make(http.Header), Body: io.NopCloser(bytes.NewReader(body)), ContentLength: length,
	}
}

type reservationCheckingBody struct {
	t       *testing.T
	store   *filestorage.Store
	reader  io.Reader
	checked bool
}

func (b *reservationCheckingBody) Read(p []byte) (int, error) {
	if !b.checked {
		b.checked = true
		if reserved := b.store.Status().Reserved; reserved == 0 {
			b.t.Error("pull read source body before reserving capacity")
		}
	}
	return b.reader.Read(p)
}

func (*reservationCheckingBody) Close() error { return nil }

type countingPullBody struct {
	reader io.Reader
	reads  int
}

func (b *countingPullBody) Read(p []byte) (int, error) {
	b.reads++
	return b.reader.Read(p)
}

func (*countingPullBody) Close() error { return nil }

func TestStoragePullStreamsHashesCommitsAndAdvertises(t *testing.T) {
	f := newStorageUploadFixture(t)
	content := []byte("pulled through the guarded client")
	hash := sha256.Sum256(content)
	var hits atomic.Int32
	netguard.SetRoundTripperForTest(t, paymentRoundTripFunc(func(r *http.Request) (*http.Response, error) {
		hits.Add(1)
		if r.URL.String() != "https://public.example/content" {
			t.Fatalf("pull URL = %s", r.URL)
		}
		response := pullResponse(http.StatusOK, content, int64(len(content)))
		response.Body = &reservationCheckingBody{t: t, store: f.store, reader: bytes.NewReader(content)}
		response.Header.Set("Content-Type", "text/plain")
		return response, nil
	}))
	beforeLists := f.wallet.listCalls.Load()
	status, answer := storageAuthFetch(t, f, f.operator, http.MethodPost, "/admin/storage/pull", map[string]any{
		"sourceURL": "https://public.example/content", "sha256": hex.EncodeToString(hash[:]), "retentionPeriod": 60,
	})
	if status != http.StatusOK || answer["status"] != "success" || answer["size"] != float64(len(content)) {
		t.Fatalf("pull = %d %#v", status, answer)
	}
	if hits.Load() != 1 {
		t.Fatalf("pull source hits = %d, want 1", hits.Load())
	}
	if f.wallet.listCalls.Load() <= beforeLists || f.wallet.createCalls.Load() != 1 {
		t.Fatalf("pull did not use advert wallet lookup/mint: lists=%d->%d creates=%d", beforeLists, f.wallet.listCalls.Load(), f.wallet.createCalls.Load())
	}
	objects, _, err := f.store.List("", false, 10)
	if err != nil || len(objects) != 1 || objects[0].Hash != hex.EncodeToString(hash[:]) {
		t.Fatalf("pulled objects = %+v, %v", objects, err)
	}
	file, _, ok, err := f.store.OpenContent(objects[0].ID)
	if err != nil || !ok {
		t.Fatalf("open pulled content: ok=%v err=%v", ok, err)
	}
	got, readErr := io.ReadAll(file)
	_ = file.Close()
	if readErr != nil || !bytes.Equal(got, content) {
		t.Fatalf("pulled bytes = %q, %v", got, readErr)
	}
}

func TestStoragePullMismatchIsDiscardedAndReservationReleased(t *testing.T) {
	f := newStorageUploadFixture(t)
	content := []byte("wrong pulled bytes")
	wanted := sha256.Sum256([]byte("different hash"))
	netguard.SetRoundTripperForTest(t, paymentRoundTripFunc(func(*http.Request) (*http.Response, error) {
		return pullResponse(http.StatusOK, content, int64(len(content))), nil
	}))
	status, answer := storageAuthFetch(t, f, f.operator, http.MethodPost, "/admin/storage/pull", map[string]any{
		"sourceURL": "https://public.example/mismatch", "sha256": hex.EncodeToString(wanted[:]), "retentionPeriod": 60,
	})
	if status != http.StatusBadRequest || answer["code"] != "ERR_HASH_MISMATCH" {
		t.Fatalf("mismatched pull = %d %#v", status, answer)
	}
	if st := f.store.Status(); st.Used != 0 || st.Reserved != 0 || st.FileCount != 0 {
		t.Fatalf("mismatched pull left storage: %+v", st)
	}
}

func TestStoragePullRefusesBlockedPrivateRedirectAndOversizeSources(t *testing.T) {
	content := []byte("blocked pull")
	hash := sha256.Sum256(content)
	hashHex := hex.EncodeToString(hash[:])

	t.Run("blocked before network", func(t *testing.T) {
		f := newStorageUploadFixture(t)
		if err := f.store.BlockHash(hashHex); err != nil {
			t.Fatal(err)
		}
		var hits atomic.Int32
		netguard.SetRoundTripperForTest(t, paymentRoundTripFunc(func(*http.Request) (*http.Response, error) {
			hits.Add(1)
			return pullResponse(http.StatusOK, content, int64(len(content))), nil
		}))
		status, answer := storageAuthFetch(t, f, f.operator, http.MethodPost, "/admin/storage/pull", map[string]any{
			"sourceURL": "https://public.example/blocked", "sha256": hashHex, "retentionPeriod": 60,
		})
		if status != http.StatusForbidden || answer["code"] != "ERR_HASH_BLOCKED" || hits.Load() != 0 {
			t.Fatalf("blocked pull = %d %#v hits=%d", status, answer, hits.Load())
		}
	})

	t.Run("no room before network", func(t *testing.T) {
		f := newStorageUploadFixtureConfigured(t, nil, func(opts *filestorage.Options) {
			opts.MaxBytes = 0
		})
		var hits atomic.Int32
		netguard.SetRoundTripperForTest(t, paymentRoundTripFunc(func(*http.Request) (*http.Response, error) {
			hits.Add(1)
			return pullResponse(http.StatusOK, content, int64(len(content))), nil
		}))
		status, answer := storageAuthFetch(t, f, f.operator, http.MethodPost, "/admin/storage/pull", map[string]any{
			"sourceURL": "https://public.example/full", "sha256": hashHex, "retentionPeriod": 60,
		})
		if status != http.StatusInsufficientStorage || answer["code"] != "ERR_STORAGE_FULL" || hits.Load() != 0 {
			t.Fatalf("no-room pull = %d %#v hits=%d", status, answer, hits.Load())
		}
	})

	t.Run("private", func(t *testing.T) {
		f := newStorageUploadFixture(t)
		status, answer := storageAuthFetch(t, f, f.operator, http.MethodPost, "/admin/storage/pull", map[string]any{
			"sourceURL": "https://127.0.0.1/content", "sha256": hashHex, "retentionPeriod": 60,
		})
		if status != http.StatusBadRequest || answer["code"] != "ERR_PULL_SOURCE" {
			t.Fatalf("private pull = %d %#v", status, answer)
		}
	})

	t.Run("redirect", func(t *testing.T) {
		f := newStorageUploadFixture(t)
		var hits atomic.Int32
		netguard.SetRoundTripperForTest(t, paymentRoundTripFunc(func(*http.Request) (*http.Response, error) {
			hits.Add(1)
			response := pullResponse(http.StatusFound, nil, 0)
			response.Header.Set("Location", "https://public.example/other")
			return response, nil
		}))
		status, answer := storageAuthFetch(t, f, f.operator, http.MethodPost, "/admin/storage/pull", map[string]any{
			"sourceURL": "https://public.example/redirect", "sha256": hashHex, "retentionPeriod": 60,
		})
		if status != http.StatusBadGateway || answer["code"] != "ERR_PULL_SOURCE" || hits.Load() != 1 {
			t.Fatalf("redirect pull = %d %#v hits=%d", status, answer, hits.Load())
		}
	})

	t.Run("unknown length over cap", func(t *testing.T) {
		f := newStorageUploadFixtureConfigured(t, nil, func(opts *filestorage.Options) {
			opts.MaxObjectBytes = 4
		})
		netguard.SetRoundTripperForTest(t, paymentRoundTripFunc(func(*http.Request) (*http.Response, error) {
			return pullResponse(http.StatusOK, []byte("12345"), -1), nil
		}))
		status, answer := storageAuthFetch(t, f, f.operator, http.MethodPost, "/admin/storage/pull", map[string]any{
			"sourceURL": "https://public.example/no-length", "sha256": strings.Repeat("0", 64), "retentionPeriod": 60,
		})
		if status != http.StatusBadRequest || answer["code"] != "ERR_SIZE_MISMATCH" {
			t.Fatalf("unknown-length oversize pull = %d %#v", status, answer)
		}
		if st := f.store.Status(); st.Used != 0 || st.Reserved != 0 || st.FileCount != 0 {
			t.Fatalf("oversize pull left storage: %+v", st)
		}
	})

	t.Run("body longer than declared", func(t *testing.T) {
		f := newStorageUploadFixture(t)
		netguard.SetRoundTripperForTest(t, paymentRoundTripFunc(func(*http.Request) (*http.Response, error) {
			return pullResponse(http.StatusOK, []byte("12345"), 4), nil
		}))
		status, answer := storageAuthFetch(t, f, f.operator, http.MethodPost, "/admin/storage/pull", map[string]any{
			"sourceURL": "https://public.example/overlong", "sha256": strings.Repeat("0", 64), "retentionPeriod": 60,
		})
		if status != http.StatusBadRequest || answer["code"] != "ERR_SIZE_MISMATCH" {
			t.Fatalf("overlong declared pull = %d %#v", status, answer)
		}
		if st := f.store.Status(); st.Used != 0 || st.Reserved != 0 || st.FileCount != 0 {
			t.Fatalf("overlong pull left storage: %+v", st)
		}
	})

	t.Run("declared size over cap is not read", func(t *testing.T) {
		f := newStorageUploadFixtureConfigured(t, nil, func(opts *filestorage.Options) {
			opts.MaxObjectBytes = 4
		})
		body := &countingPullBody{reader: strings.NewReader("12345")}
		netguard.SetRoundTripperForTest(t, paymentRoundTripFunc(func(*http.Request) (*http.Response, error) {
			response := pullResponse(http.StatusOK, nil, 5)
			response.Body = body
			return response, nil
		}))
		status, answer := storageAuthFetch(t, f, f.operator, http.MethodPost, "/admin/storage/pull", map[string]any{
			"sourceURL": "https://public.example/declared-oversize", "sha256": strings.Repeat("0", 64), "retentionPeriod": 60,
		})
		if status != http.StatusBadRequest || answer["code"] != "ERR_INVALID_SIZE" || body.reads != 0 {
			t.Fatalf("declared oversize pull = %d %#v reads=%d", status, answer, body.reads)
		}
	})
}
