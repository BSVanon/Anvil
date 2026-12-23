package main

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BSVanon/Anvil/internal/api"
	"github.com/BSVanon/Anvil/internal/config"
	"github.com/BSVanon/Anvil/internal/doctor"
	"github.com/BSVanon/Anvil/internal/headers"
	"github.com/BSVanon/Anvil/internal/nodepost"
	"github.com/BSVanon/Anvil/internal/txrelay"
	"github.com/BSVanon/Anvil/internal/wallet"
	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/syndtr/goleveldb/leveldb"
)

func writeNodePostDoctorJournal(t *testing.T, dir string) (id, coin, topic string) {
	t.Helper()
	parent := transaction.NewTransaction()
	parent.Inputs = []*transaction.TransactionInput{{SourceTXID: &chainhash.Hash{1}, UnlockingScript: script.NewFromBytes([]byte{script.OpTRUE})}}
	parent.Outputs = []*transaction.TransactionOutput{{Satoshis: 50, LockingScript: script.NewFromBytes([]byte{script.OpTRUE})}}
	parent.MerklePath = transaction.NewMerklePath(1, [][]*transaction.PathElement{{{Hash: parent.TxID(), Txid: new(true)}}})
	tx := transaction.NewTransaction()
	tx.Inputs = []*transaction.TransactionInput{{
		SourceTXID: parent.TxID(), SourceTransaction: parent, UnlockingScript: script.NewFromBytes([]byte{script.OpTRUE}),
	}}
	tx.Outputs = []*transaction.TransactionOutput{{Satoshis: 1, LockingScript: script.NewFromBytes([]byte{script.OpTRUE})}}
	beef, err := tx.AtomicBEEF(false)
	if err != nil {
		t.Fatal(err)
	}
	id, coin, topic = tx.TxID().String(), parent.TxID().String()+".0", "tm_private_fixture"
	candidate := nodepost.Candidate{
		TxID: id, Signed: beef, Reference: "ref", Funding: []string{coin},
		Change: []nodepost.Change{{Index: 0, Prefix: "cHJlZml4", Suffix: "c3VmZml4"}},
	}
	p := nodepost.Open(dir, 0, nodepost.Dependencies{
		Headers: nodePostDoctorHeaders{}, Wallet: nodePostDoctorWallet{change: candidate.Change},
	})
	if got, err := p.Submit(t.Context(), topic, beef, candidate.Reference, candidate.Funding); err != nil || got != id {
		t.Fatalf("write posting journal: %q %v", got, err)
	}
	return id, coin, topic
}

type nodePostDoctorHeaders struct{ nodepost.PostingHeaders }

func (nodePostDoctorHeaders) CurrentHeight(context.Context) (uint32, error) { return 10, nil }

type nodePostDoctorWallet struct {
	nodepost.Wallet
	change []nodepost.Change
}

func (w nodePostDoctorWallet) SnapshotChange(context.Context, nodepost.Candidate) ([]nodepost.Change, error) {
	return w.change, nil
}

func writeNodePostDoctorTip(t *testing.T, dir string, tip uint32) {
	t.Helper()
	db, err := leveldb.OpenFile(filepath.Join(dir, "headers"), nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Put([]byte("tip"), binary.BigEndian.AppendUint32(nil, tip), nil); err != nil {
		_ = db.Close()
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestNodePostOperatorDoctor(t *testing.T) {
	dir := t.TempDir()
	id, coin, topic := writeNodePostDoctorJournal(t, dir)
	writeNodePostDoctorTip(t, dir, 16)
	chain, err := headers.NewTestStore(filepath.Join(dir, "headers"))
	if err != nil {
		t.Fatal(err)
	}
	defer chain.Close()
	cfg := &config.Config{}
	cfg.Node.DataDir = dir
	rt := &nodeRuntime{cfg: cfg, headerStore: chain, configPath: filepath.Join(dir, "anvil.toml")}
	rt.wireNodePost(nil, nil, nil)
	server := api.NewServer(api.ServerConfig{AuthToken: "token", HeaderStore: chain, Broadcaster: txrelay.NewBroadcaster(txrelay.NewMempool(), nil, nil), Admin: rt.adminConfig()})
	get := func(path, token string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		if token != "" {
			req.Header.Set("X-Anvil-Auth", token)
		}
		rec := httptest.NewRecorder()
		server.Handler().ServeHTTP(rec, req)
		return rec
	}
	response := get("/admin/doctor", "token")
	if response.Code != http.StatusOK || !strings.Contains(response.Body.String(), `"blocks":6`) ||
		!strings.Contains(response.Body.String(), topic) || !strings.Contains(response.Body.String(), coin) ||
		!strings.Contains(response.Body.String(), id) || !strings.Contains(response.Body.String(), `"code":"advert_pending"`) {
		t.Fatalf("operator alarm missing: %d", response.Code)
	}
	for _, path := range []string{"/status", "/admin/doctor"} {
		if rec := get(path, ""); strings.Contains(rec.Body.String(), topic) {
			t.Fatalf("unauthenticated route %s disclosed pending topic", path)
		}
	}
	original := doctorReportAdminGet
	doctorReportAdminGet = func(_ string, token string) map[string]any {
		var result map[string]any
		if err := json.Unmarshal(get("/admin/doctor", token).Body.Bytes(), &result); err != nil {
			return nil
		}
		return result
	}
	t.Cleanup(func() { doctorReportAdminGet = original })
	cfg.API.AuthToken = "token"
	output := captureStdout(t, func() { doctorAdvertChecks(cfg, true) })
	for _, value := range []string{topic, id, coin, "6 blocks"} {
		if !strings.Contains(output, value) {
			t.Fatalf("CLI omitted %q from %q", value, output)
		}
	}
	results := doctorReportRegisteredHealth(cfg, doctor.Inputs{})
	for _, result := range results {
		if result.ID == nodepost.DoctorID && result.Fields["topic"] == topic {
			return
		}
	}
	t.Fatal("structured CLI report omitted the node advert alarm")
}

func TestWalletReplaceAdvertRefusesRunningDaemon(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "anvil.toml")
	if err := os.WriteFile(path, []byte(fmt.Sprintf("[node]\ndata_dir = %q\n", dir)), 0600); err != nil {
		t.Fatal(err)
	}
	rt := nodeRuntime{}
	cfg := &config.Config{}
	cfg.Node.DataDir, cfg.Identity.WIF = dir, guidedTestWIF
	t.Setenv("ANVIL_IDENTITY_WIF", guidedTestWIF)
	rt.lockAdvertDataDir(cfg)
	defer rt.close()
	err := walletReplaceAdvert([]string{"tm_fixture", "-config", path})
	if !errors.Is(err, nodepost.ErrDaemonRunning) {
		t.Fatalf("replacement command did not respect daemon lock: %v", err)
	}
}

func TestNodePostWireWithoutHeaders(t *testing.T) {
	cfg := &config.Config{}
	cfg.Node.DataDir = t.TempDir()
	rt := &nodeRuntime{cfg: cfg}
	rt.wireNodePost(&wallet.NodeWallet{}, nil, nil)
	if rt.nodePoster == nil || len(rt.cleanups) != 0 {
		t.Fatal("partial startup should open the journal inspector without starting a worker")
	}
}

func TestNodePostBuiltDoctorJSON(t *testing.T) {
	dir := t.TempDir()
	bin := filepath.Join(dir, "anvil")
	build := exec.CommandContext(t.Context(), "/usr/local/go/bin/go", "build", "-buildvcs=false", "-o", bin, ".")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build: %v %s", err, out)
	}
	path := nodePostTestConfig(t, dir)
	id, coin, topic := writeNodePostDoctorJournal(t, dir)
	check := func(code string, expectedBlocks *float64) {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), bin, "doctor", "--json", "-config", path)
		cmd.Env = append(os.Environ(), "ANVIL_IDENTITY_WIF="+guidedTestWIF)
		out, err := cmd.Output()
		if err != nil {
			t.Fatalf("doctor: %v", err)
		}
		var result struct {
			Results []doctor.Result `json:"results"`
		}
		if err := json.Unmarshal(out, &result); err != nil || len(result.Results) != 1 {
			t.Fatalf("doctor JSON: %s (%v)", out, err)
		}
		row := result.Results[0]
		if row.ID != doctor.NodePostID || string(row.Code) != code || row.Status != doctor.StatusWarn ||
			row.Fields["topic"] != topic || row.Fields["txid"] != id || row.Fields["coin"] != coin {
			t.Fatalf("posting alarm: %+v", row)
		}
		blocks, present := row.Fields["blocks"]
		if expectedBlocks == nil {
			if present || !strings.Contains(row.Summary, "unknown") {
				t.Fatalf("unknown tip rendered a height: %+v", row)
			}
		} else if blocks != *expectedBlocks {
			t.Fatalf("posting alarm blocks = %v, want %v", blocks, *expectedBlocks)
		}
	}
	check("tip_unknown", nil)
	writeNodePostDoctorTip(t, dir, 16)
	check("advert_pending", new(float64(6)))
}

func nodePostTestConfig(t *testing.T, dir string) string {
	t.Helper()
	path := filepath.Join(dir, "anvil.toml")
	body := fmt.Sprintf("[node]\ndata_dir = %q\napi_listen = %q\n", dir, freeLoopbackAddress(t))
	if err := os.WriteFile(path, []byte(body), 0600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestNodePostStartupLocksOnlyEnabledWallet(t *testing.T) {
	dir := t.TempDir()
	path := nodePostTestConfig(t, dir)
	t.Setenv("ANVIL_IDENTITY_WIF", "")
	if err := walletReplaceAdvert([]string{"tm_fixture", "-config", path}); !errors.Is(err, nodepost.ErrReplacement) {
		t.Fatalf("wallet-disabled offline command returned %v", err)
	}
	cfg := &config.Config{}
	cfg.Node.DataDir = dir
	rt := &nodeRuntime{}
	rt.lockAdvertDataDir(cfg)
	defer rt.close()
	lockPath := filepath.Join(dir, "nodepost.lock")
	if _, err := os.Stat(lockPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("wallet disabled created a daemon lock: %v", err)
	}
	lock, err := nodepost.LockDataDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	rt.lockAdvertDataDir(cfg) // a wallet-disabled node can start with the lock held
	lock.Close()
	cfg.Identity.WIF = guidedTestWIF
	rt.lockAdvertDataDir(cfg)
	if lock, err := nodepost.LockDataDir(dir); !errors.Is(err, nodepost.ErrDaemonRunning) {
		if lock != nil {
			lock.Close()
		}
		t.Fatalf("wallet-enabled daemon did not acquire the lock: %v", err)
	}
}

func TestNodePostReplaceAdvertLoadsSiblingEnv(t *testing.T) {
	dir := t.TempDir()
	path := nodePostTestConfig(t, dir)
	t.Setenv("ANVIL_IDENTITY_WIF", "")
	if err := os.WriteFile(filepath.Join(dir, "anvil.env"), []byte("ANVIL_IDENTITY_WIF="+guidedTestWIF+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	lock, err := nodepost.LockDataDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	if err := walletReplaceAdvert([]string{"tm_fixture", "-config", path}); !errors.Is(err, nodepost.ErrDaemonRunning) {
		t.Fatalf("replace-advert did not respect the daemon lock: %v", err)
	}
	if os.Getenv("ANVIL_IDENTITY_WIF") != guidedTestWIF {
		t.Fatal("replace-advert did not load the identity from the sibling environment file")
	}
}

func TestNodePostSettingsDefault(t *testing.T) {
	path := nodePostTestConfig(t, t.TempDir())
	cfg, err := config.Load(path)
	if err != nil || cfg.Wallet.NodePostAlarmBlocks != 6 {
		t.Fatalf("wallet alarm default not effective: %v", err)
	}
	rt := &nodeRuntime{cfg: cfg, configPath: path}
	server := api.NewServer(api.ServerConfig{AuthToken: "token", Admin: rt.adminConfig()})
	cli := cliJSONValue(t, func() { cmdConfig([]string{"show", "-config", path}) })
	admin := adminRouteValue(t, server, "token", "/admin/settings")
	for _, value := range []any{cli, admin} {
		var found bool
		for _, raw := range value.([]any) {
			entry := raw.(map[string]any)
			if entry["key"] == "wallet.node_post_alarm_blocks" && entry["value"] == float64(6) {
				found = true
			}
		}
		if !found {
			t.Fatal("posting default missing from settings list")
		}
	}
}
