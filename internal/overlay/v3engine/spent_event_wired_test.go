package v3engine

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/sidecar"
)

// The production wiring: an engine built with a side-car registry reports a
// committed spend to a side-car granted overlay.spent, through the journal and
// the signed feed, with no test override.
func TestSpentReachesTheFeedThroughTheRegistry(t *testing.T) {
	dir := t.TempDir()
	port, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := port.Addr().String()
	_ = port.Close()
	if err := os.WriteFile(filepath.Join(dir, "sidecar-control.json"), []byte(fmt.Sprintf(`{"listen":%q}`, addr)), 0o600); err != nil {
		t.Fatal(err)
	}
	registry := sidecar.New(dir, nil)
	control := registry.EnableControl(dir, ":65535")
	t.Cleanup(control.Close)
	entry := sidecar.DefaultEntry("spy", "http://127.0.0.1:1")
	entry.Events = []string{"overlay.spent"}
	if err := registry.Add(entry); err != nil {
		t.Fatal(err)
	}
	secret, ok := sidecar.NewSecrets(dir).Secret(entry.Name)
	if !ok {
		t.Fatal("no secret for the entry")
	}
	se := newStallingEngineQuota(t, nil, 0, func(cfg *Config) { cfg.Sidecars = registry })
	fx := newCommitFixture(t)
	admitOffer(t, se.eng, fx)
	submitSpend(t, se, fx)

	client := &http.Client{Timeout: 5 * time.Second}
	t.Cleanup(client.CloseIdleConnections)
	want := fmt.Sprintf(`{"topic":%q,"txid":%q,"vout":0,"spending_txid":%q}`,
		commitDeclaredTopic, fx.offer.TxID().String(), fx.spend.TxID().String())
	var got []string
	for id := uint64(1); id < 200; id++ {
		req, _ := http.NewRequest(http.MethodGet, "http://"+addr+"/sidecar/v1/events?limit=10", nil)
		fields := sidecar.RequestFields{Method: req.Method, Path: req.URL.EscapedPath(), RawQuery: req.URL.RawQuery, Name: entry.Name,
			Timestamp: time.Now().Unix(), RequestID: fmt.Sprintf("%016x", id), BodySHA256: sha256.Sum256(nil)}
		req.Header.Set(sidecar.HeaderName, entry.Name)
		req.Header.Set(sidecar.HeaderTimestamp, strconv.FormatInt(fields.Timestamp, 10))
		req.Header.Set(sidecar.HeaderRequestID, fields.RequestID)
		req.Header.Set(sidecar.HeaderSignature, sidecar.SignRequest(secret, fields))
		resp, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode == http.StatusOK {
			var page struct{ Events []sidecar.Event }
			if err := json.Unmarshal(body, &page); err != nil {
				t.Fatal(err)
			}
			got = got[:0]
			for _, event := range page.Events {
				if event.Family != "overlay.spent" {
					t.Fatalf("unexpected family %s", event.Family)
				}
				got = append(got, string(event.Data))
			}
			if len(got) > 0 {
				break
			}
		}
		time.Sleep(50 * time.Millisecond)
	}
	if len(got) != 1 {
		t.Fatalf("the feed holds %v, want exactly one overlay.spent", got)
	}
	var a, b map[string]any
	_ = json.Unmarshal([]byte(got[0]), &a)
	_ = json.Unmarshal([]byte(want), &b)
	if fmt.Sprint(a) != fmt.Sprint(b) {
		t.Fatalf("event %s, want %s", got[0], want)
	}
}
