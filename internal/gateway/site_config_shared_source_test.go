package gateway

import (
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/content"
	"github.com/BSVanon/Anvil/internal/ordtrack/ordtracktest"
	"github.com/BSVanon/Anvil/internal/sitesfile"
)

type serializedConfigSiteSource struct {
	txs           rawTxs
	configTxID    string
	assetTxID     string
	configStarted chan struct{}
	releaseConfig <-chan struct{}
	configCalls   atomic.Int32
	assetCalls    atomic.Int32
	mu            sync.Mutex
}

func (s *serializedConfigSiteSource) FetchRawTx(txid string) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if txid == s.configTxID {
		if s.configCalls.Add(1) == 1 {
			close(s.configStarted)
		}
		<-s.releaseConfig
	}
	if txid == s.assetTxID {
		s.assetCalls.Add(1)
	}
	return s.txs.FetchRawTx(txid)
}

func TestGatewaySiteConfigLegacySharedSource(t *testing.T) {
	wallet := ordtracktest.NewWallet(t)
	index := wallet.Fund(ordtracktest.Out{Sats: 1, Script: wallet.Inscription("text/html", []byte("index"))})
	asset := wallet.Fund(ordtracktest.Out{Sats: 1, Script: wallet.Inscription("text/css", []byte("body { color: red }"))})
	config := wallet.Fund(ordtracktest.Out{Sats: 1, Script: wallet.Inscription("text/plain", []byte(configTestJSON))})
	const assetPath = "/assets/site.css"
	site := wallet.Fund(ordtracktest.Out{Sats: 1, Script: wallet.Inscription(siteMapContentType, siteMapJSON(
		siteMapPair("index.html", index.TxID().String()+"_0"),
		siteMapPair(assetPath[1:], asset.TxID().String()+"_0"),
		siteMapPair(siteConfigMapKey, config.TxID().String()+"_0"),
	))})
	mapOutpoint := site.TxID().String() + "_0"
	txs := newRawTxs(index, asset, config, site)
	entry := sitesfile.Entry{Kind: "domain", Value: configTestHost}
	upstream := httptest.NewServer(http.NotFoundHandler())
	defer upstream.Close()
	handler := func(source content.TxSource, enabled bool) *SiteHandler {
		policy, _, _ := newTestPolicy(t, "domain "+entry.Value+"\n", &fakeTXTLookup{records: []string{"ordfs=" + mapOutpoint}})
		return NewSiteHandler(SiteHandlerConfig{
			Policy: policy, Content: content.NewServer(upstream.URL, source, nil, nil),
			ContentScope: "any", RootMaxAge: 30 * time.Second, SiteConfig: enabled,
			SiteConfigInventory: &Inventory{existing: []string{entry.Value}},
		})
	}
	legacy := handler(txs, false)
	wantRoot := configRequest(legacy, entry.Value, "/", "")
	wantAsset := configRequest(legacy, entry.Value, assetPath, "")
	if wantRoot.Code != http.StatusOK || wantAsset.Code != http.StatusOK || wantAsset.Body.String() != "body { color: red }" {
		t.Fatalf("feature-off responses = root %d, asset %d %q", wantRoot.Code, wantAsset.Code, wantAsset.Body)
	}

	release := make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	defer unblock()
	source := &serializedConfigSiteSource{
		txs: txs, configTxID: config.TxID().String(), assetTxID: asset.TxID().String(),
		configStarted: make(chan struct{}), releaseConfig: release,
	}
	active := handler(source, true)
	requireSameSiteResponse(t, configRequest(active, entry.Value, "/", ""), wantRoot)
	if got := source.assetCalls.Load(); got != 0 {
		t.Fatalf("asset fetches before asset request = %d, want 0", got)
	}

	// If the root scheduled a config fetch, let it acquire the source mutex
	// first. This reproduces the contended ordering without a scheduling race.
	active.siteConfigs.mu.Lock()
	flight := active.siteConfigs.inFlight[mapOutpoint]
	active.siteConfigs.mu.Unlock()
	if flight != nil {
		defer func() {
			unblock()
			<-flight.done
		}()
		select {
		case <-source.configStarted:
		case <-time.After(time.Second):
			t.Fatal("scheduled config fetch did not reach the shared source")
		}
	}
	assetResponse := make(chan *httptest.ResponseRecorder, 1)
	go func() { assetResponse <- configRequest(active, entry.Value, assetPath, "") }()
	select {
	case got := <-assetResponse:
		requireSameSiteResponse(t, got, wantAsset)
	case <-time.After(time.Second):
		unblock()
		<-assetResponse
		t.Fatal("uncached legacy asset waited for the config fetch on the shared source")
	}
	if got := source.assetCalls.Load(); got != 1 {
		t.Fatalf("asset fetches = %d, want 1", got)
	}
	result := active.siteMaps.load(t.Context(), mapOutpoint)
	diagnostic, err := active.loadSiteConfig(t.Context(), mapOutpoint, result.byPath, entry)
	if err != nil || !diagnostic.Listed || diagnostic.Applied {
		t.Fatalf("legacy diagnostic = %+v, %v", diagnostic, err)
	}
	requireSiteIssue(t, diagnostic.Issues, "existing_not_enabled")
	if got := source.configCalls.Load(); got != 0 {
		t.Fatalf("config fetches = %d, want 0", got)
	}
}
