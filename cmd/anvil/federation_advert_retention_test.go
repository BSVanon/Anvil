package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/BSVanon/Anvil/internal/api"
	"github.com/BSVanon/Anvil/internal/config"
	"github.com/BSVanon/Anvil/internal/doctor"
	"github.com/BSVanon/Anvil/internal/headers"
	"github.com/BSVanon/Anvil/internal/netguard"
	"github.com/BSVanon/Anvil/internal/nodepost"
	"github.com/BSVanon/Anvil/internal/overlay/declared"
	declaredlookup "github.com/BSVanon/Anvil/internal/overlay/declared/lookup"
	"github.com/BSVanon/Anvil/internal/overlay/declared/operations"
	"github.com/BSVanon/Anvil/internal/overlay/federation"
	"github.com/BSVanon/Anvil/internal/overlay/overlaytest"
	"github.com/BSVanon/Anvil/internal/overlay/provenance"
	anvilstorage "github.com/BSVanon/Anvil/internal/overlay/storage"
	"github.com/BSVanon/Anvil/internal/overlay/v3engine"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/advertiser"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-sdk/overlay"
	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/bsv-blockchain/go-sdk/wallet"
	"github.com/syndtr/goleveldb/leveldb"
)

const retentionDomain = "https://node.example"

type retentionFixture struct {
	localTracker    string
	t               *testing.T
	root, dir, file string
	head            *headers.Store
	db              *leveldb.DB
	store           *anvilstorage.Storage
	ship            *federation.SHIPStorage
	slap            *federation.SLAPStorage
	eng             *engine.Engine
	retaining       advertiser.Advertiser
	wallet          *retentionWallet
	adv             *federation.Advertiser
	state           operations.State
	bootErr         error
	chosen          bool
	builtins        []string
	selected        []string
	beforeMint      func()
	deliveries      int
	trackerStatus   int
}

func newRetentionFixture(t *testing.T, chosen bool) *retentionFixture {
	t.Helper()
	root := t.TempDir()
	dir := filepath.Join(root, "topics")
	file := filepath.Join(dir, "tm_neutral.json")
	if err := os.Mkdir(dir, 0o750); err != nil {
		t.Fatal(err)
	}
	f := &retentionFixture{t: t, root: root, dir: dir, file: file, chosen: chosen}
	f.write(file, []byte(acceptanceDeclaration("51")))
	head, err := headers.NewTestStore(filepath.Join(root, "headers"))
	if err != nil {
		t.Fatal(err)
	}
	f.head = head
	overlaytest.SeedFundingBlock(t, head)
	t.Cleanup(func() {
		if f.db != nil {
			_ = f.db.Close()
		}
		_ = head.Close()
	})
	f.rekey()
	tracker := httptest.NewServer(http.NotFoundHandler())
	t.Cleanup(tracker.Close)
	f.localTracker = tracker.URL
	netguard.SetRoundTripperForTest(t, publicationRoundTripper(func(req *http.Request) (*http.Response, error) {
		f.deliveries++
		status := f.trackerStatus
		if status == 0 {
			status = http.StatusOK
		}
		return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(trackerSteak(req))), Request: req}, nil
	}))
	return f
}

func (f *retentionFixture) write(path string, data []byte) {
	f.t.Helper()
	if err := os.WriteFile(path, data, 0o600); err != nil {
		f.t.Fatal(err)
	}
}

func (f *retentionFixture) rekey() {
	f.t.Helper()
	f.wallet = &retentionWallet{Interface: newFederationTestWallet(f.t), t: f.t}
}

func (f *retentionFixture) boot(quota int64) {
	t := f.t
	t.Helper()
	restart := f.db != nil
	if restart {
		if err := f.db.Close(); err != nil {
			t.Fatal(err)
		}
	}
	db, err := leveldb.OpenFile(filepath.Join(f.root, "overlay"), nil)
	if err != nil {
		t.Fatal(err)
	}
	f.db, f.store = db, anvilstorage.New(db)
	f.ship, f.slap = federation.NewSHIPStorage(db), federation.NewSLAPStorage(db)
	f.adv = federation.NewAdvertiser(f.wallet, retentionDomain, f.ship, f.slap, f.store)
	f.state = operations.State{}
	builtins := f.builtins
	if builtins == nil {
		builtins = []string{}
	}
	cfg := &v3engine.Config{
		Storage: f.store, LookupDB: db, HeadersStore: f.head, DeclaredDir: f.dir,
		HostingURL: retentionDomain, BuiltinTopics: builtins, SHIPStorage: f.ship, SLAPStorage: f.slap, TopicMaxBytes: quota,
		OnDeclaredLoad: func(loaded []declared.Loaded, refused []declared.Refused, _ map[string]*declaredlookup.LookupService, _ map[string]bool) {
			for _, item := range loaded {
				f.state.Loaded = append(f.state.Loaded, operations.Entry{File: item.File, Manager: item.Decl.Manager, Service: item.Decl.Service})
			}
			for _, item := range refused {
				f.state.Refused = append(f.state.Refused, operations.Refusal{File: item.File, Code: string(item.Code)})
			}
		},
	}
	f.eng, f.bootErr = newOverlayWithAdvertRetention(cfg, &f.state, restart, newFederationTestLogger(), shipTestIdentity(t, f.wallet))
	f.eng.SLAPTrackers = []string{f.localTracker}
	f.retaining = nil
}

func (f *retentionFixture) sync(queuedWithdrawal ...bool) {
	f.t.Helper()
	limited := limitedAdvertiser{Advertiser: f.adv}
	if f.beforeMint != nil {
		limited.create = func(data []*advertiser.AdvertisementData) (overlay.TaggedBEEF, error) {
			f.beforeMint()
			return f.adv.CreateAdvertisements(data)
		}
	}
	if f.chosen {
		selected := f.selected
		if selected == nil {
			selected = []string{"tm_neutral", "ls_neutral"}
		}
		plan, _ := planPublishedTopics(f.eng, selected)
		if f.retaining == nil {
			f.retaining = retainDeclaredAdverts(limited, f.root, plan.wants, &f.bootErr, hostedAdvertNames(f.eng))
		}
		if f.adv.Automatic == nil {
			f.adv.Automatic = f.chosenActions()
		}
		trackers := publicationTrackers{ship: []string{"https://tracker.example"}, slap: []string{"https://tracker.example"}}
		err := syncChosenAdvertisements(f.t.Context(), f.eng, f.retaining, plan, trackers)
		if err != nil && len(queuedWithdrawal) == 0 {
			f.t.Fatal(err)
		}
		actions := automaticAdvertActions(f.adv)
		f.settleChosen(actions.poster.(*nodepost.Poster))
		if err == nil {
			// A withdrawal publishes once it has settled; a caller expecting
			// a refusing tracker sees that refusal here.
			retryErr := actions.retryDelivery(f.t.Context(), f.eng, nil, newFederationTestLogger())
			if retryErr != nil && len(queuedWithdrawal) == 0 {
				f.t.Fatal(retryErr)
			}
			if retryErr == nil {
				advertRetentionFor(f.retaining).pruneRemovals(f.t.Context(), newFederationTestLogger())
			}
		}
	} else {
		if f.retaining == nil {
			f.retaining = retainDeclaredAdverts(limited, f.root, hostedAdvertNames(f.eng), &f.bootErr)
		}
		f.eng.Advertiser = f.retaining
		if err := syncAdvertisementsOnce(f.t.Context(), f.eng, newFederationTestLogger()); err != nil {
			f.t.Fatal(err)
		}
	}
}

func (f *retentionFixture) mint(extra ...*advertiser.AdvertisementData) {
	f.t.Helper()
	items := []*advertiser.AdvertisementData{
		{Protocol: overlay.ProtocolSHIP, TopicOrServiceName: "tm_neutral"},
		{Protocol: overlay.ProtocolSLAP, TopicOrServiceName: "ls_neutral"},
	}
	if !f.chosen {
		items = append(items,
			&advertiser.AdvertisementData{Protocol: overlay.ProtocolSHIP, TopicOrServiceName: "tm_ship"},
			&advertiser.AdvertisementData{Protocol: overlay.ProtocolSHIP, TopicOrServiceName: "tm_slap"},
			&advertiser.AdvertisementData{Protocol: overlay.ProtocolSLAP, TopicOrServiceName: "ls_ship"},
			&advertiser.AdvertisementData{Protocol: overlay.ProtocolSLAP, TopicOrServiceName: "ls_slap"})
	}
	tagged, err := f.adv.CreateAdvertisements(append(items, extra...))
	if err != nil {
		f.t.Fatal(err)
	}
	if _, err := v3engine.Submit(provenance.WithIngress(f.t.Context(), provenance.IngressPublic), f.eng, tagged, engine.SubmitModeCurrent, nil); err != nil {
		f.t.Fatal(err)
	}
	f.assertPair(f.adv, true)
}

func (f *retentionFixture) assertPair(adv *federation.Advertiser, want bool) {
	f.t.Helper()
	for protocol, name := range map[overlay.Protocol]string{overlay.ProtocolSHIP: "tm_neutral", overlay.ProtocolSLAP: "ls_neutral"} {
		found := false
		ads, err := adv.FindAllAdvertisements(protocol)
		if err != nil {
			f.t.Fatal(err)
		}
		for _, ad := range ads {
			if ad.TopicOrService == name {
				found = true
			}
		}
		if found != want {
			f.t.Errorf("%s %s present = %v, want %v", protocol, name, found, want)
		}
	}
}

func (f *retentionFixture) doctorServer() http.Handler {
	return api.NewServer(api.ServerConfig{AuthToken: "retention-token", Admin: api.AdminConfig{
		TopicDir: f.dir, TopicBoot: f.state, TopicsEnabled: true, AdvertRetentionBootError: f.bootErr != nil,
	}}).Handler()
}

func (f *retentionFixture) admin(method, path string) *httptest.ResponseRecorder {
	f.t.Helper()
	req := httptest.NewRequest(method, path, nil)
	req.Header.Set("X-Anvil-Auth", "retention-token")
	res := httptest.NewRecorder()
	f.doctorServer().ServeHTTP(res, req)
	if res.Code != http.StatusOK {
		f.t.Fatalf("%s %s: %d %s", method, path, res.Code, res.Body)
	}
	return res
}

func (f *retentionFixture) assertDoctor(topic, code string) {
	f.t.Helper()
	cliCfg := &config.Config{}
	cliCfg.Node.DataDir = f.root
	cliCfg.Overlay.Enabled = true
	out := captureStdout(f.t, func() { doctorDeclaredTopicCheck(cliCfg) })
	if !strings.Contains(out, "advertisement") || !strings.Contains(out, topic) || !strings.Contains(out, code) {
		f.t.Errorf("CLI retention warning absent: %s", out)
	}
	var response struct{ Results []doctor.Result }
	if err := json.Unmarshal(f.admin(http.MethodGet, "/admin/doctor").Body.Bytes(), &response); err != nil {
		f.t.Fatal(err)
	}
	for _, result := range response.Results {
		if result.ID == "overlay.declared_advert_retention" && result.Status == doctor.StatusWarn &&
			result.Fields["refusal_code"] == code && (topic == "" || result.Fields["topic"] == topic) {
			return
		}
	}
	f.t.Errorf("admin retention warning absent for %q (%s)", topic, code)
}

func TestDeclaredAdvertisementsSurviveRefusedRestart(t *testing.T) {
	cases := []struct{ event, body, code string }{
		{"damaged", "{", "invalid"},
		{"unknown-field", strings.Replace(acceptanceDeclaration("51"), "{", `{"future_field":true,`, 1), "invalid"},
		{"upgrade-format", strings.Replace(acceptanceDeclaration("51"), `"anvil_topic":1`, `"anvil_topic":2`, 1), "unsupported_version"},
	}
	for _, path := range []string{"legacy", "chosen"} {
		for _, tc := range cases {
			t.Run(path+"/"+tc.event, func(t *testing.T) {
				f := newRetentionFixture(t, path == "chosen")
				f.boot(0)
				if len(f.state.Loaded) != 1 || f.bootErr != nil {
					t.Fatalf("declaration unavailable before first reconciliation: %+v %v", f.state, f.bootErr)
				}
				f.mint()
				f.write(f.file, []byte(tc.body))
				f.boot(0)
				if len(f.state.Loaded) != 0 || len(f.state.Refused) != 1 || f.state.Refused[0].Code != tc.code {
					t.Fatalf("unexpected boot state: %+v", f.state)
				}
				f.sync()
				if f.wallet.revokes != 0 || f.deliveries != 0 {
					t.Errorf("refused declaration caused a revoke: builds=%d deliveries=%d", f.wallet.revokes, f.deliveries)
				}
				f.assertPair(f.adv, true)
				f.assertDoctor("tm_neutral", tc.code)
			})
		}
	}
}

func TestDeclaredAdvertExplicitRemoval(t *testing.T) {
	for _, path := range []string{"legacy-cli", "chosen-admin"} {
		t.Run(path, func(t *testing.T) {
			f := newRetentionFixture(t, path == "chosen-admin")
			f.boot(0)
			f.mint()
			f.write(f.file, []byte("{"))
			f.boot(0)
			f.sync()
			f.assertPair(f.adv, true)
			if f.chosen {
				f.admin(http.MethodDelete, "/admin/topics/tm_neutral")
			} else {
				node := newAcceptanceNode(t, "advert-remove")
				node.rewriteConfig(t, func(raw string) string {
					return replaceConfigValue(t, raw, "node", "data_dir", `"`+f.root+`"`)
				})
				runTopicCLIAsRoot(t, "remove", "-config", node.configPath, "tm_neutral")
			}
			f.sync()
			f.assertPair(f.adv, false)
			if f.wallet.revokes == 0 {
				t.Fatal("explicit removal did not build a revocation")
			}
		})
	}
}

// The wallet funds mints from the headers fixture and signs revocations with
// the SDK wallet. Signed spends go through the same overlay submit as a node.
type retentionWallet struct {
	wallet.Interface
	t        *testing.T
	revokes  int
	mints    int
	tx       *transaction.Transaction
	beef     *transaction.Beef
	proofTxs map[string]*transaction.Transaction
}

func (w *retentionWallet) CreateAction(_ context.Context, args wallet.CreateActionArgs, _ string) (*wallet.CreateActionResult, error) {
	if len(args.Inputs) == 0 {
		w.mints++
		var outputs []*transaction.TransactionOutput
		for _, output := range args.Outputs {
			outputs = append(outputs, &transaction.TransactionOutput{LockingScript: script.NewFromBytes(output.LockingScript), Satoshis: output.Satoshis})
		}
		tx := overlaytest.SpendingTx(w.t, outputs...)
		body, err := tx.AtomicBEEF(true)
		return &wallet.CreateActionResult{Tx: body}, err
	}
	w.revokes++
	beef, err := transaction.NewBeefFromBytes(args.InputBEEF)
	if err != nil {
		return nil, err
	}
	tx := transaction.NewTransaction()
	for _, input := range args.Inputs {
		source := beef.FindTransactionByHash(&input.Outpoint.Txid)
		if source == nil {
			w.t.Fatalf("missing revoke input source %s", input.Outpoint)
		}
		unlock := script.Script{}
		w.keepProofFixture(source)
		tx.AddInputFromTx(source, input.Outpoint.Index, nil)
		tx.Inputs[len(tx.Inputs)-1].UnlockingScript = &unlock
	}
	tx.AddOutput(&transaction.TransactionOutput{LockingScript: script.NewFromBytes([]byte{script.OpTRUE})})
	w.tx, w.beef = tx, beef
	body, err := tx.AtomicBEEF(true)
	return &wallet.CreateActionResult{SignableTransaction: &wallet.SignableTransaction{Tx: body, Reference: []byte("withdraw-" + strconv.Itoa(w.revokes))}}, err
}

func (w *retentionWallet) SignAction(_ context.Context, args wallet.SignActionArgs, _ string) (*wallet.SignActionResult, error) {
	for index, spend := range args.Spends {
		w.tx.Inputs[index].UnlockingScript = script.NewFromBytes(spend.UnlockingScript)
	}
	if _, err := w.beef.MergeTransaction(w.tx); err != nil {
		return nil, err
	}
	body, err := w.beef.AtomicBytes(w.tx.TxID())
	return &wallet.SignActionResult{Tx: body}, err
}
