package main

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/content"
	"github.com/BSVanon/Anvil/internal/doctor"
	"github.com/BSVanon/Anvil/internal/gateway"
	"github.com/BSVanon/Anvil/internal/netguard"
	"github.com/BSVanon/Anvil/internal/ordtrack/ordtracktest"
	"github.com/BSVanon/Anvil/internal/sitewatch"
	"github.com/BSVanon/Anvil/internal/txsource"
)

type watchEncodedBody struct{ read atomic.Int64 }

func (b *watchEncodedBody) Read(p []byte) (int, error) {
	const advertisedSize = 90 << 20
	n := min(len(p), advertisedSize-int(b.read.Load()))
	if n == 0 {
		return 0, io.EOF
	}
	clear(p[:n])
	b.read.Add(int64(n))
	return n, nil
}

func (*watchEncodedBody) Close() error { return nil }

type watchBodyTransport map[string]*watchEncodedBody

func (tr watchBodyTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	txid := strings.Split(r.URL.Path, "/")[2]
	body := tr[txid]
	if body == nil {
		return nil, fmt.Errorf("unexpected watch transaction")
	}
	return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: body}, nil
}

func TestWatchWireBoundsExpectedBodies(t *testing.T) {
	n := newTrackingNode(t)
	t.Cleanup(n.srv.Close)
	tr := make(watchBodyTransport)
	const configName = "config.example"
	configID := fmt.Sprintf("%064x", 9)
	tr[configID] = &watchEncodedBody{}
	configPoint := configID + "_0"
	mapBody := fmt.Appendf(nil, `{"_anvil/site.json":%q}`, configPoint)
	configMapTx := n.w.Spend(t, []ordtracktest.In{{Tx: n.fund(100_000)}},
		ordtracktest.Out{Sats: 1, Script: n.w.Inscription("ord-fs/json", mapBody)}, ordtracktest.Out{Sats: 90_000})
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, configMapTx.TxID().String()+".tx"), configMapTx.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	n.srv.ContentServer().SetTxFolder(txsource.NewFolderSource(dir, 1<<20, nil))
	sites := map[string]sitewatch.SiteConfig{configName: {Origin: op(configMapTx, 0)}}
	for i := range 3 {
		txid := fmt.Sprintf("%064x", i+1)
		tr[txid] = &watchEncodedBody{}
		sites[fmt.Sprintf("map-%d.example", i)] = sitewatch.SiteConfig{Origin: txid + "_0"}
	}
	netguard.SetRoundTripperForTest(t, tr)
	providers, err := txsource.NewProvidersWithPolicies([]string{txsource.WhatsOnChain},
		txsource.URLOverrides{WhatsOnChain: "http://provider.invalid"}, quietLogger,
		txsource.Policies{txsource.WhatsOnChain: {RatePerSec: 100, Burst: 8, RequestTimeout: time.Second}})
	if err != nil {
		t.Fatal(err)
	}
	n.srv.ContentServer().SetProviders(providers)
	rt := nodeRuntime{srv: n.srv}
	cfg := sitewatch.RunnerConfig{Resolve: func(_ context.Context, origin string, _ int) (content.VersionLocation, error) {
		return content.VersionLocation{Outpoint: origin, ContentOutpoint: origin}, nil
	}}
	rt.wireWatchExpected(&cfg, nil)
	store, err := sitewatch.Open(n.cfg.Node.DataDir, sitewatch.Config{Sites: sites})
	if err != nil {
		t.Fatal(err)
	}
	r := sitewatch.NewRunner(store, cfg)
	r.Pass(t.Context())
	rows := r.DoctorResults()[len(sites):]
	wantConfig := gateway.EvaluateSiteConfig(make([]byte, gateway.SiteConfigMaxBytes+1),
		map[string]string{gateway.SiteConfigMapKey: configPoint})
	if wantConfig.Applied || len(wantConfig.Issues) != 1 || wantConfig.Issues[0].Code != "too_large" {
		t.Fatalf("unexpected G1 oversize config verdict: %+v", wantConfig)
	}
	for i, row := range rows {
		want, site := "map_invalid", fmt.Sprintf("map-%d.example", i-1)
		if i == 0 {
			want, site = "config_dropped", configName
		}
		if row.ID != doctor.WatchSiteConfigID || row.Fields["code"] != want {
			t.Errorf("%s verdict = %+v, want %s", site, row, want)
		}
	}
	for id, body := range tr {
		limit := gateway.SiteMapMaxBytes
		if id == configID {
			limit = gateway.SiteConfigMaxBytes
		}
		// Hex doubles the raw cap. Allow CRLF and the single overflow byte.
		if got, want := body.read.Load(), int64(2*(limit+(64<<10))+3); got != want {
			t.Errorf("provider read = %d, want %d", got, want)
		}
	}
}
