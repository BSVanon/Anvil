package main

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BSVanon/Anvil/internal/api"
	"github.com/BSVanon/Anvil/internal/config"
	"github.com/BSVanon/Anvil/internal/nodepost"
	"github.com/BSVanon/Anvil/internal/overlay/federation"
	"github.com/bsv-blockchain/go-overlay-discovery-services/pkg/ship"
	"github.com/bsv-blockchain/go-overlay-discovery-services/pkg/slap"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/advertiser"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-sdk/overlay"
	"github.com/bsv-blockchain/go-sdk/overlay/lookup"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/bsv-blockchain/go-sdk/wallet"
)

const (
	advertTestToken = "operator-test-token"
	advertNewDomain = "https://new.example"
	advertOldDomain = "https://old.example"
	advertPass      = "an identity test passphrase"
	advertFee       = uint64(81)
)

type advertAdminFixture struct {
	seed   *advertSeed
	eng    *engine.Engine
	server *api.Server
	wallet *advertActionWallet
	adv    *federation.Advertiser
	key    *ec.PrivateKey
	ops    *api.AdminAdvertisements
}

func newAdvertAdminFixture(t *testing.T) *advertAdminFixture {
	t.Helper()
	seed := newAdvertSeed(t)
	shipLookup := ship.NewLookupService(seed.ship)
	slapLookup := slap.NewLookupService(seed.slap)
	eng := engine.NewEngine(&engine.Config{
		Storage: seed.store, ChainTracker: channelsCLIChain{height: 1000},
		Managers: map[string]engine.TopicManager{
			"tm_ship": ship.NewTopicManager(seed.ship, shipLookup),
			"tm_slap": slap.NewTopicManager(seed.slap, slapLookup),
		},
		LookupServices: map[string]engine.LookupService{
			"ls_ship": federation.NewSHIPFormulaLookup(shipLookup, seed.ship),
			"ls_slap": federation.NewSLAPFormulaLookup(slapLookup, seed.slap),
		},
	})
	f := &advertAdminFixture{seed: seed, eng: eng}
	f.key, _ = ec.NewPrivateKey()
	f.adv, f.wallet = f.advertiser(t, f.key, advertNewDomain)
	dir := filepath.Dir(seed.dbPath)
	f.wirePosting(t, newAdvertTestPoster(dir), newAdvertFixtureConfig(dir, f.adv.HostingURL))
	return f
}

func newAdvertFixtureConfig(dir, url string) *config.Config {
	cfg := &config.Config{}
	cfg.Node.DataDir, cfg.Node.PublicURL = dir, url
	return cfg
}

func (f *advertAdminFixture) adminRuntime(t *testing.T, p *nodepost.Poster, cfg *config.Config) *nodeRuntime {
	t.Helper()
	rt := &nodeRuntime{cfg: cfg, logger: newFederationTestLogger(), v3Eng: f.eng,
		shipStore: f.seed.ship, slapStore: f.seed.slap, anvilStore: f.seed.store, nodePoster: p}
	t.Cleanup(rt.close)
	return rt
}

func (f *advertAdminFixture) wirePosting(t *testing.T, p *nodepost.Poster, cfg *config.Config) {
	t.Helper()
	rt := f.adminRuntime(t, p, cfg)
	rt.wireAdminAdvertisements(f.adv.Wallet, f.wallet.actionState, nil)
	f.adv, f.ops = rt.advertOps.Advertiser, rt.advertOps
	f.ops.Trackers = nil
	f.server = f.newServer(t, f.ops, false)
}

func (f *advertAdminFixture) newServer(t *testing.T, ops *api.AdminAdvertisements, trustProxy bool) *api.Server {
	t.Helper()
	server := api.NewServer(api.ServerConfig{AuthToken: advertTestToken, TrustProxy: trustProxy, Admin: api.AdminConfig{
		Advertisements: ops,
	}})
	t.Cleanup(server.Close)
	return server
}

func (f *advertAdminFixture) advertiser(t *testing.T, key *ec.PrivateKey, domain string) (*federation.Advertiser, *advertActionWallet) {
	t.Helper()
	pw, err := wallet.NewWallet(key)
	if err != nil {
		t.Fatal(err)
	}
	w := &advertActionWallet{seedWallet: seedWallet{pw: pw}, t: t}
	return federation.NewAdvertiser(w, domain, f.seed.ship, f.seed.slap, f.seed.store), w
}

func (f *advertAdminFixture) mint(t *testing.T, adv *federation.Advertiser, protocol overlay.Protocol, name string) transaction.Outpoint {
	t.Helper()
	tagged, err := adv.CreateAdvertisements([]*advertiser.AdvertisementData{{Protocol: protocol, TopicOrServiceName: name}})
	if err != nil {
		t.Fatal(err)
	}
	if err := advertRevocationSubmitter(f.eng)(t.Context(), tagged); err != nil {
		t.Fatal(err)
	}
	_, _, txid, err := transaction.ParseBeef(tagged.Beef)
	if err != nil {
		t.Fatal(err)
	}
	return transaction.Outpoint{Txid: *txid, Index: 0}
}

func (f *advertAdminFixture) request(t *testing.T, method, path, remote, token string, payload any) *httptest.ResponseRecorder {
	t.Helper()
	var body []byte
	if payload != nil {
		var err error
		body, err = json.Marshal(payload)
		if err != nil {
			t.Fatal(err)
		}
	}
	req := httptest.NewRequest(method, path, bytes.NewReader(body))
	req.RemoteAddr = remote
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")

	answer := httptest.NewRecorder()
	f.server.Handler().ServeHTTP(answer, req)
	return answer
}

func (f *advertAdminFixture) lookup(t *testing.T, service, query string, expect ...transaction.Outpoint) {
	t.Helper()
	answer, err := f.eng.Lookup(t.Context(), &lookup.LookupQuestion{Service: service, Query: json.RawMessage(query)})
	if err != nil || len(answer.Outputs) != len(expect) {
		t.Fatalf("lookup %s = %+v, %v; want %d results", service, answer, err, len(expect))
	}
	for i, item := range answer.Outputs {
		_, _, txid, err := transaction.ParseBeef(item.Beef)
		if err != nil || *txid != expect[i].Txid || item.OutputIndex != expect[i].Index {
			t.Fatalf("lookup output %d: wrong outpoint, %v", i, err)
		}
	}
}

func (f *advertAdminFixture) cliConfig(t *testing.T) string {
	t.Helper()
	ht := httptest.NewServer(f.server.Handler())
	t.Cleanup(ht.Close)
	root := t.TempDir()
	path := filepath.Join(root, "anvil.toml")
	cfg := fmt.Sprintf("[node]\ndata_dir=%q\napi_listen=%q\n[api]\nauth_token=%q\n[bsv]\nnodes=[]\n[arc]\nenabled=false\n",
		root, strings.TrimPrefix(ht.URL, "http://"), advertTestToken)
	if err := os.WriteFile(path, []byte(cfg), 0600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestAdvertCLIListAndRevokeStale(t *testing.T) {
	f := newAdvertAdminFixture(t)
	old, _ := f.advertiser(t, f.key, advertOldDomain)
	stale := f.mint(t, old, overlay.ProtocolSHIP, "tm_example")
	surplus := f.mint(t, f.adv, overlay.ProtocolSHIP, "tm_example")
	current := f.mint(t, f.adv, overlay.ProtocolSHIP, "tm_example")
	addOrphanAdvert(t, f.adv, *reconcileOutpoint(0xe3))
	path := f.cliConfig(t)
	cli := func(args ...string) []byte {
		t.Helper()
		var stdout bytes.Buffer
		if err := runAdvertCommand(append(args, "--config", path, "--json"), &stdout, io.Discard, nil); err != nil {
			t.Fatal(err)
		}
		return stdout.Bytes()
	}
	var rows []federation.OwnedAdvertisement
	if err := json.Unmarshal(cli("list"), &rows); err != nil {
		t.Fatal(err)
	}
	got := map[transaction.Outpoint]federation.AdvertisementState{}
	for _, row := range rows {
		if row.Advertisement != nil {
			t.Fatal("list returned internal spend data")
		}
		got[row.Outpoint] = row.State
	}
	if len(got) != 4 || got[stale] != federation.AdvertisementStaleDomain || got[surplus] != federation.AdvertisementSurplus ||
		got[current] != federation.AdvertisementCurrent || got[*reconcileOutpoint(0xe3)] != federation.AdvertisementUnspendable {
		t.Fatalf("states = %v", got)
	}
	var dry api.AdvertRevokeResult
	if err := json.Unmarshal(cli("revoke", "--stale", "--dry-run"), &dry); err != nil ||
		len(dry.Selection) != 2 || len(dry.Revoked) != 0 || dry.FeeSatoshis == 0 || dry.TxID != "" ||
		f.wallet.createCalls != 0 || f.wallet.signCalls != 0 {
		t.Fatalf("dry run = %+v, %v", dry, err)
	}
	// Each withdrawal is pending until it settles; the repeat then confirms it.
	var spent api.AdvertRevokeResult
	if err := json.Unmarshal(cli("revoke", "--stale"), &spent); err != nil || spent.Status != "pending" || spent.TxID == "" {
		t.Fatalf("unsettled revoke result = %+v, %v", spent, err)
	}
	settleAdvertEntries(t, f.ops.DataDir)
	if err := json.Unmarshal(cli("revoke", "--stale"), &spent); err != nil || spent.FeeSatoshis != advertFee ||
		len(spent.Revoked) != 2 || spent.TxID == "" || f.wallet.createCalls != 1 || f.wallet.signCalls != 1 {
		t.Fatalf("revoke result = %+v, %v", spent, err)
	}
	f.lookup(t, "ls_ship", `{"topics":["tm_example"]}`, current)
	cli("revoke", "--outpoint", current.String())
	f.lookup(t, "ls_ship", `{"topics":["tm_example"]}`, current)
	settleAdvertEntries(t, f.ops.DataDir)
	cli("revoke", "--outpoint", current.String())
	f.lookup(t, "ls_ship", `{"topics":["tm_example"]}`)
}

func TestAdvertRevokeRetiredIdentity(t *testing.T) {
	f := newAdvertAdminFixture(t)
	key, err := ec.NewPrivateKey()
	if err != nil {
		t.Fatal(err)
	}
	retired, retiredWallet := f.advertiser(t, key, advertOldDomain)
	f.mint(t, retired, overlay.ProtocolSHIP, "tm_example")
	f.mint(t, retired, overlay.ProtocolSLAP, "ls_example")
	dir := t.TempDir()
	raw := advertTestBundle(t, key)
	path := filepath.Join(dir, "retired.id")
	if err := os.WriteFile(path, raw, 0600); err != nil {
		t.Fatal(err)
	}
	bundle, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })

	var preview bytes.Buffer
	passphrase := []byte(advertPass)
	prompt := func(io.Writer) ([]byte, error) { return passphrase, nil }
	args := []string{"revoke", "--identity-bundle", path, "--all", "--dry-run", "--json", "--config", f.cliConfig(t)}
	if err := runAdvertCommand(args, &preview, io.Discard, prompt); err != nil {
		t.Fatal(err)
	}
	var dry api.AdvertRevokeResult
	if err := json.Unmarshal(preview.Bytes(), &dry); err != nil || len(dry.Selection) != 2 ||
		dry.FeeSatoshis == 0 || f.wallet.createCalls != 0 || !bytes.Equal(passphrase, make([]byte, len(passphrase))) {
		t.Fatal("retired CLI preview did not select both records without spending and wipe the prompt buffer")
	}
	assertNoAdvertSecret(t, key, preview.Bytes())
	response := f.request(t, "POST", "/admin/adverts/revoke", "[::1]:1234", advertTestToken,
		map[string]any{"all": true, "identity_bundle": bundle, "passphrase": advertPass})
	// Pending until it settles; the repeat then confirms it.
	pendingAdvertID(t, response.Code, response.Body.Bytes())
	settleAdvertEntries(t, f.ops.DataDir)
	response = f.request(t, "POST", "/admin/adverts/revoke", "[::1]:1234", advertTestToken,
		map[string]any{"all": true, "identity_bundle": bundle, "passphrase": advertPass})
	if response.Code != http.StatusOK || f.wallet.createCalls != 1 || f.wallet.signCalls != 1 ||
		retiredWallet.createCalls != 0 || retiredWallet.signCalls != 0 {
		t.Fatalf("retired revoke = %d %s, node actions %d/%d, retired actions %d/%d", response.Code, response.Body, f.wallet.createCalls, f.wallet.signCalls, retiredWallet.createCalls, retiredWallet.signCalls)
	}
	var result api.AdvertRevokeResult
	if err := json.Unmarshal(response.Body.Bytes(), &result); err != nil || len(result.Revoked) != 2 || result.FeeSatoshis != advertFee {
		t.Fatalf("retired revoke result = %+v, %v", result, err)
	}
	f.lookup(t, "ls_ship", `{"topics":["tm_example"]}`)
	f.lookup(t, "ls_slap", `{"service":"ls_example"}`)
	for _, body := range [][]byte{response.Body.Bytes(), logs.Bytes(), bundle} {
		assertNoAdvertSecret(t, key, body)
	}
	rows, err := f.adv.OwnedAdvertisements(t.Context(), key.PubKey().ToDERHex())
	if err != nil || len(rows) != 0 {
		t.Fatalf("retired records still present: %d, %v", len(rows), err)
	}
	assertNoAdvertFiles(t, key, dir)
	assertNoAdvertFiles(t, key, f.seed.dbPath)
}

func advertTestBundle(t *testing.T, key *ec.PrivateKey) []byte {
	t.Helper()
	payload := validIdentityTestPayload(key.Wif(), key.PubKey().ToDERHex(), "standard")
	defer wipeIdentityPayload(payload)
	raw, err := sealIdentityPayload(payload, []byte(advertPass))
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func assertNoAdvertSecret(t *testing.T, key *ec.PrivateKey, body []byte) {
	t.Helper()
	if bytes.Contains(body, key.Serialize()) || bytes.Contains(body, []byte(hex.EncodeToString(key.Serialize()))) ||
		bytes.Contains(body, []byte(key.Wif())) || bytes.Contains(body, []byte(advertPass)) {
		t.Fatal("response, file or log contains retired identity secret")
	}
}

func assertNoAdvertFiles(t *testing.T, key *ec.PrivateKey, dir string) {
	t.Helper()
	err := filepath.WalkDir(dir, func(path string, entry os.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}
		raw, err := os.ReadFile(path)
		if err == nil {
			assertNoAdvertSecret(t, key, raw)
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
}
