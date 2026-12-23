package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/api"
	"github.com/BSVanon/Anvil/internal/config"
	"github.com/BSVanon/Anvil/internal/sidecar"
	hoststorage "github.com/BSVanon/Anvil/internal/storage"
	"github.com/stretchr/testify/require"
)

// readEvents reads the entry's feed from the control socket, retrying while the
// journal opens, and returns the status and decoded events of one page.
func readEvents(t *testing.T, addr string, entry sidecar.Entry, secret, query string, id uint64) (int, []sidecar.Event) {
	t.Helper()
	client := &http.Client{Timeout: 5 * time.Second}
	t.Cleanup(client.CloseIdleConnections)
	for range 50 {
		req, err := http.NewRequest(http.MethodGet, "http://"+addr+"/sidecar/v1/events?"+query, nil)
		require.NoError(t, err)
		fields := sidecar.RequestFields{Method: req.Method, Path: req.URL.EscapedPath(), RawQuery: req.URL.RawQuery, Name: entry.Name,
			Timestamp: time.Now().Unix(), RequestID: fmt.Sprintf("%016x", id), BodySHA256: sha256.Sum256(nil)}
		req.Header.Set(sidecar.HeaderName, entry.Name)
		req.Header.Set(sidecar.HeaderTimestamp, strconv.FormatInt(fields.Timestamp, 10))
		req.Header.Set(sidecar.HeaderRequestID, fields.RequestID)
		req.Header.Set(sidecar.HeaderSignature, sidecar.SignRequest(secret, fields))
		resp, err := client.Do(req)
		require.NoError(t, err)
		body, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		require.NoError(t, err)
		id++
		if resp.StatusCode == http.StatusServiceUnavailable && bytes.Contains(body, []byte("ERR_SIDECAR_JOURNAL_OPENING")) {
			time.Sleep(100 * time.Millisecond)
			continue
		}
		var page struct{ Events []sidecar.Event }
		if resp.StatusCode == http.StatusOK {
			require.NoError(t, json.Unmarshal(body, &page))
		}
		return resp.StatusCode, page.Events
	}
	t.Fatal("sidecar journal did not open")
	return 0, nil
}

// The daemon's own wiring: a real storage host's upload, renewal-free expiry
// and the registry's spent-output source reach a granted side-car's feed with
// only their fields, and a side-car granted other families sees none of them.
func TestSidecarNewFamiliesFromDaemonWiring(t *testing.T) {
	data := t.TempDir()
	var clock atomic.Int64
	clock.Store(1_800_000_000)
	now := func() time.Time { return time.Unix(clock.Load(), 0) }
	store, err := hoststorage.Open(hoststorage.Options{
		Dir: filepath.Join(data, hoststorage.DirName), Enabled: true, MaxBytes: 1 << 20, MaxObjectBytes: 1 << 20,
		MinRetentionMinutes: 60, MaxRetentionMinutes: 525600, Now: now,
		FreeBytes: func(string) (int64, error) { return 100 << 30, nil },
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })

	reserved, err := net.Listen("tcp4", "127.0.0.1:0")
	require.NoError(t, err)
	addr := reserved.Addr().String()
	require.NoError(t, reserved.Close())
	require.NoError(t, os.WriteFile(filepath.Join(data, "sidecar-control.json"), []byte(fmt.Sprintf(`{"listen":%q}`, addr)), 0600))
	granted := sidecar.DefaultEntry("granted", "http://127.0.0.1:1")
	granted.Events = []string{"overlay.spent", "storage.stored", "storage.renewed", "storage.expired"}
	other := sidecar.DefaultEntry("other", "http://127.0.0.1:1")
	other.Events = []string{"chain.tip"}
	registry := sidecar.New(data, nil)
	require.NoError(t, registry.Add(granted))
	require.NoError(t, registry.Add(other))
	secrets := sidecar.NewSecrets(data)
	grantedSecret, ok := secrets.Secret(granted.Name)
	require.True(t, ok)
	otherSecret, ok := secrets.Secret(other.Name)
	require.True(t, ok)

	rt := &nodeRuntime{cfg: &config.Config{Node: config.NodeConfig{DataDir: data, APIListen: ":65535"}}, hostStore: store}
	srv := api.NewServer(api.ServerConfig{})
	t.Cleanup(srv.Close)
	rt.loadSidecars()
	rt.prepareSidecars(srv)()
	t.Cleanup(rt.close)

	content := []byte("daemon wired content")
	sum := sha256.Sum256(content)
	hash := hex.EncodeToString(sum[:])
	res, err := store.Reserve(int64(len(content)), 60, time.Minute)
	require.NoError(t, err)
	obj, err := store.Put(res.ID, bytes.NewReader(content), hoststorage.PutMeta{Uploader: "02" + strings.Repeat("ab", 32), MimeType: "text/plain", RetentionMinutes: 60})
	require.NoError(t, err)
	store.ReportStored(obj) // the upload handler does this once the advert is kept
	rt.sidecars.RecordSpent("tm_sample", strings.Repeat("1", 64), 2, strings.Repeat("2", 64))
	clock.Store(obj.Expiry + 10)
	expired, err := store.ExpireObjects()
	require.NoError(t, err)
	require.Equal(t, 1, expired)

	want := []struct{ family, data string }{
		{"storage.stored", fmt.Sprintf(`{"hash":%q,"size":%d,"expiry":%d}`, hash, len(content), obj.Expiry)},
		{"overlay.spent", fmt.Sprintf(`{"topic":"tm_sample","txid":%q,"vout":2,"spending_txid":%q}`, strings.Repeat("1", 64), strings.Repeat("2", 64))},
		{"storage.expired", fmt.Sprintf(`{"hash":%q,"size":%d,"expiry":%d}`, hash, len(content), obj.Expiry)},
	}
	var events []sidecar.Event
	require.Eventually(t, func() bool {
		status, page := readEvents(t, addr, granted, grantedSecret, "limit=10", uint64(time.Now().UnixNano()))
		events = page
		return status == http.StatusOK && len(page) == len(want)
	}, 5*time.Second, 20*time.Millisecond)
	for i, event := range events {
		require.Equal(t, want[i].family, event.Family)
		require.JSONEq(t, want[i].data, string(event.Data))
		require.NotContains(t, string(event.Data), "uploader")
		require.NotContains(t, string(event.Data), "127.0.0.1")
	}

	// A side-car with no new grant sees none of it, and may not ask.
	status, page := readEvents(t, addr, other, otherSecret, "limit=10", 1<<40)
	require.Equal(t, http.StatusOK, status)
	require.Empty(t, page)
	for i, family := range []string{"overlay.spent", "storage.stored", "storage.renewed", "storage.expired"} {
		status, _ := readEvents(t, addr, other, otherSecret, "families="+family, 1<<41+uint64(i))
		require.Equal(t, http.StatusForbidden, status, family)
	}
}

// The daemon's own wiring of the storage host: wireAPI opens the store and
// connects it to the journal, so a kept upload reaches a granted side-car's
// feed. The test sets nothing on the runtime beyond what a boot has.
func TestSidecarStorageEventsThroughWireAPI(t *testing.T) {
	data := t.TempDir()
	reserved, err := net.Listen("tcp4", "127.0.0.1:0")
	require.NoError(t, err)
	addr := reserved.Addr().String()
	require.NoError(t, reserved.Close())
	require.NoError(t, os.WriteFile(filepath.Join(data, "sidecar-control.json"), []byte(fmt.Sprintf(`{"listen":%q}`, addr)), 0600))
	entry := sidecar.DefaultEntry("observer", "http://127.0.0.1:1")
	entry.Events = []string{"storage.stored"}
	require.NoError(t, sidecar.New(data, nil).Add(entry))
	secret, ok := sidecar.NewSecrets(data).Secret(entry.Name)
	require.True(t, ok)

	cfg := &config.Config{Node: config.NodeConfig{DataDir: data, APIListen: "127.0.0.1:0"}}
	cfg.Storage = config.StorageConfig{Enabled: true, MaxBytes: 1 << 20, MaxObjectBytes: 1 << 20, MinRetentionMinutes: 60, MaxRetentionMinutes: 525600}
	rt := &nodeRuntime{cfg: cfg, logger: newFederationTestLogger(), spends: &spendVerification{}}
	t.Cleanup(rt.close)
	rt.wireAPI()
	require.NotNil(t, rt.hostStore, "wireAPI left the storage host's store unwired")

	content := []byte("wired through the daemon")
	sum := sha256.Sum256(content)
	res, err := rt.hostStore.Reserve(int64(len(content)), 60, time.Minute)
	require.NoError(t, err)
	obj, err := rt.hostStore.Put(res.ID, bytes.NewReader(content), hoststorage.PutMeta{MimeType: "text/plain", RetentionMinutes: 60})
	require.NoError(t, err)
	rt.hostStore.ReportStored(obj)

	var events []sidecar.Event
	require.Eventually(t, func() bool {
		status, page := readEvents(t, addr, entry, secret, "limit=10", uint64(time.Now().UnixNano()))
		events = page
		return status == http.StatusOK && len(page) == 1
	}, 5*time.Second, 20*time.Millisecond)
	require.Equal(t, "storage.stored", events[0].Family)
	require.JSONEq(t, fmt.Sprintf(`{"hash":%q,"size":%d,"expiry":%d}`, hex.EncodeToString(sum[:]), len(content), obj.Expiry), string(events[0].Data))
}
