package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/BSVanon/Anvil/internal/config"
	anvilwallet "github.com/BSVanon/Anvil/internal/wallet"
)

const summaryTxid = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"

// summaryNode answers /wallet/summary with a count-only body and any
// /wallet/outputs request with a listing that names a transaction. It counts
// the listing requests.
func summaryNode(t *testing.T, summary anvilwallet.WalletSummary) (*walletStub, string) {
	t.Helper()
	body, err := json.Marshal(summary)
	if err != nil {
		t.Fatal(err)
	}
	stub, configPath, _ := newWalletStub(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/wallet/summary":
			_, _ = w.Write(body)
		case "/wallet/outputs":
			_, _ = w.Write([]byte(`{"totalOutputs":5,"outputs":[` +
				`{"satoshis":1,"spendable":true,"outpoint":"` + summaryTxid + `.0"},` +
				`{"satoshis":2,"spendable":true,"outpoint":"` + summaryTxid + `.1"},` +
				`{"satoshis":3,"spendable":true,"outpoint":"` + summaryTxid + `.2"},` +
				`{"satoshis":4,"spendable":true,"outpoint":"` + summaryTxid + `.3"},` +
				`{"satoshis":5,"spendable":true,"outpoint":"` + summaryTxid + `.4"}]}`))
		default:
			http.NotFound(w, r)
		}
	})
	stubBond(t, 0, nil)
	return stub, configPath
}

func settledSummary() anvilwallet.WalletSummary {
	return anvilwallet.WalletSummary{
		Balances:     map[string]uint64{"default": 6_000_000_000, "bond": 7},
		Transactions: map[string]int64{"completed": 4, "failed": 2},
		Reconcile:    anvilwallet.ReconcileSnapshot{Enabled: true, Settled: true},
	}
}

// T-3.1 (CLI): a balance above 2^32 sats is exact, in the text and the JSON.
func TestWalletCLIBalanceAboveFourBillionIsExact(t *testing.T) {
	stub, configPath := summaryNode(t, settledSummary())
	out, _, code := runWallet(t, "", "-config", configPath)
	if code != 0 || !strings.Contains(out, "6000000000 sats") {
		t.Fatalf("code=%d out=%q", code, out)
	}
	out, _, code = runWallet(t, "", "-config", configPath, "-json")
	if code != 0 {
		t.Fatalf("exit %d", code)
	}
	var got walletSummary
	if err := json.Unmarshal([]byte(out), &got); err != nil {
		t.Fatal(err)
	}
	if got.SpendableSats != 6_000_000_000 || got.Balances["default"] != 6_000_000_000 {
		t.Fatalf("summary = %#v", got)
	}
	if stub.count("/wallet/outputs") != 0 {
		t.Fatal("bare `anvil wallet` listed outputs")
	}
}

// T-3.3 (CLI): by default nothing names a transaction or outpoint, and no
// listing is requested; --list prints one page.
func TestWalletCLIDefaultsAreCountOnlyAndListPages(t *testing.T) {
	stub, configPath := summaryNode(t, settledSummary())
	for _, args := range [][]string{
		{"-config", configPath}, {"-config", configPath, "-json"},
		{"outputs", "-config", configPath}, {"outputs", "-config", configPath, "-json"},
		{"outputs", "-basket", "default", "-config", configPath},
	} {
		out, _, code := runWallet(t, "", args...)
		if code != 0 || strings.Contains(out, summaryTxid) {
			t.Fatalf("%v: code=%d out=%q", args, code, out)
		}
	}
	if stub.count("/wallet/outputs") != 0 {
		t.Fatal("a default command listed outputs")
	}
	out, _, code := runWallet(t, "", "outputs", "--list", "--limit", "2", "--offset", "1", "-config", configPath)
	if code != 0 || strings.Count(out, summaryTxid) != 2 || !strings.Contains(out, "2 of 5 outputs shown") ||
		!strings.Contains(out, summaryTxid+".1") || !strings.Contains(out, summaryTxid+".2") {
		t.Fatalf("code=%d out=%q", code, out)
	}
	out, _, code = runWallet(t, "", "outputs", "--list", "--limit", "2", "--offset", "4", "-config", configPath, "-json")
	var page struct {
		TotalOutputs int `json:"totalOutputs"`
		Outputs      []struct {
			Satoshis uint64 `json:"satoshis"`
		} `json:"outputs"`
	}
	if err := json.Unmarshal([]byte(out), &page); err != nil || code != 0 || page.TotalOutputs != 5 ||
		len(page.Outputs) != 1 || page.Outputs[0].Satoshis != 5 {
		t.Fatalf("code=%d err=%v out=%q", code, err, out)
	}
	if _, _, code := runWallet(t, "", "outputs", "--list", "--limit", "0", "-config", configPath); code != 1 {
		t.Fatalf("a zero limit was accepted: code=%d", code)
	}
}

// T-3.2: the doctor reads the summary and makes no listing call.
func TestDoctorWalletReadsSummaryAndNeverLists(t *testing.T) {
	var listings atomic.Int32
	body, _ := json.Marshal(settledSummary())
	node := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasPrefix(r.URL.Path, "/wallet/outputs"):
			listings.Add(1)
			t.Errorf("the doctor requested %s", r.URL.RequestURI())
			http.Error(w, "no listing", http.StatusTeapot)
		case r.URL.Path == "/wallet/summary" && r.Header.Get("Authorization") == "Bearer operator":
			_, _ = w.Write(body)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(node.Close)
	var issues int
	out := captureStdout(t, func() { issues = doctorWalletChecks(&config.Config{}, node.URL, "operator", false) })
	if issues != 0 || listings.Load() != 0 || !strings.Contains(out, "wallet balance: 6000000000 sats") {
		t.Fatalf("issues=%d listings=%d out=%q", issues, listings.Load(), out)
	}
}

func TestDoctorWalletStates(t *testing.T) {
	with := func(change func(*anvilwallet.WalletSummary)) anvilwallet.WalletSummary {
		s := settledSummary()
		change(&s)
		return s
	}
	cases := []struct {
		name   string
		s      anvilwallet.WalletSummary
		issues int
		want   string
	}{
		{"settled passes", settledSummary(), 0, "wallet balance: 6000000000 sats"},
		{"repair running is information", with(func(s *anvilwallet.WalletSummary) {
			s.RepairActive, s.Reconcile.Settled, s.Reconcile.Backlog, s.Reconcile.RepairPasses = true, false, 42, 2
		}), 0, "wallet repair running; the first pass on a large wallet can take hours (42 transactions left"},
		{"repair running labels the balance", with(func(s *anvilwallet.WalletSummary) {
			s.RepairActive, s.Reconcile.Settled = true, false
		}), 0, "not yet checked against the chain"},
		{"repair unfinished after three passes", with(func(s *anvilwallet.WalletSummary) {
			s.RepairActive, s.Reconcile.Settled, s.Reconcile.Backlog, s.Reconcile.RepairPasses = true, false, 7, 3
		}), 1, "wallet repair is not finished after 3 passes"},
		{"restart re-check reports backfill progress", with(func(s *anvilwallet.WalletSummary) {
			s.RepairActive, s.Reconcile.Settled, s.Reconcile.RecheckingAfterRestart = true, false, true
			s.Reconcile.PassesCompleted, s.Reconcile.BackfillBacklog, s.Reconcile.BackfillPasses = 9, 12000, 2
		}), 0, "wallet repair re-checking after restart; backfill has 12000 transactions left (2 backfill passes done)"},
		{"unfundable default outputs", with(func(s *anvilwallet.WalletSummary) {
			s.Unfundable = anvilwallet.UnfundableBalance{Count: 2, Satoshis: 895000}
		}), 1, "wallet.funding: 2 default-basket outputs (895000 sats) cannot be used for funding"},
		{"last cycle failed", with(func(s *anvilwallet.WalletSummary) { s.Reconcile.LastCycleFailed = true }), 1, "last cycle failed"},
		{"stuck", with(func(s *anvilwallet.WalletSummary) { s.Reconcile.Stuck = 2 }), 1, "2 wallet transactions stay unresolved"},
		{"stranded", with(func(s *anvilwallet.WalletSummary) { s.Reconcile.Stranded = 3 }), 0, "3 coins are stranded behind dead transactions (report only)"},
		{"failed but live", with(func(s *anvilwallet.WalletSummary) { s.Reconcile.Totals.FailedLive = 1 }), 0, "1 wallet transactions marked failed are mined or seen on chain (report only)"},
		{"partial balance is a lower bound", with(func(s *anvilwallet.WalletSummary) { s.Partial = []string{"default"} }), 0, "wallet balance: at least 6000000000 sats"},
		{"reconciler disabled", with(func(s *anvilwallet.WalletSummary) { s.Reconcile.Enabled = false }), 1, "reconciler is disabled"},
		{"zero balance with storage keeps its hint", with(func(s *anvilwallet.WalletSummary) { s.Balances["default"] = 0 }), 0, "sudo anvil info"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var issues int
			cfg := &config.Config{}
			cfg.Storage.Enabled = true
			// A storage node that advertises its files, so storage adverts
			// spend: a wallet, the overlay and an HTTPS public URL.
			cfg.Identity.WIF, cfg.Overlay.Enabled, cfg.Node.PublicURL = paymentTestWIF, true, "https://node.invalid"
			out := captureStdout(t, func() { issues = doctorWalletReport(cfg, &tc.s, false) })
			if issues != tc.issues || !strings.Contains(out, tc.want) {
				t.Fatalf("issues=%d want %d, output %q lacks %q", issues, tc.issues, out, tc.want)
			}
			if strings.Contains(out, summaryTxid) {
				t.Fatalf("doctor output names a transaction: %q", out)
			}
			if tc.name == "restart re-check reports backfill progress" && strings.Contains(out, "not finished after") {
				t.Fatalf("restart re-check used the main-pass warning: %q", out)
			}
			if tc.name == "settled passes" && !strings.Contains(out, "wallet.funding: all spendable default-basket outputs can be used for funding") {
				t.Fatalf("settled funding check was not OK: %q", out)
			}
		})
	}
}

func TestDoctorLegacyFundingDetails(t *testing.T) {
	summary := settledSummary()
	summary.Unfundable = anvilwallet.UnfundableBalance{Count: 4, Satoshis: 100_000}
	summary.LegacyScans = []anvilwallet.LegacyScanDetail{
		{Outpoint: summaryTxid + ":0", State: anvilwallet.LegacyScanIdentity},
		{Outpoint: summaryTxid + ":1", State: anvilwallet.LegacyScanSpent},
		{Outpoint: summaryTxid + ":2", State: anvilwallet.LegacyScanElsewhere, Address: "fixture-address"},
		{Outpoint: summaryTxid + ":3", State: anvilwallet.LegacyScanUnknown},
	}
	out := captureStdout(t, func() {
		if issues := doctorWalletReport(&config.Config{}, &summary, false); issues != 1 {
			t.Fatalf("issues = %d, want 1", issues)
		}
	})
	for _, want := range []string{
		summaryTxid + ":0 is unspent at the identity address and the next wallet scan will sweep it",
		summaryTxid + ":1 is spent on chain and the next wallet scan will remove the record",
		summaryTxid + ":2 is unspent at fixture-address and this wallet cannot sign for it. Operator action is required",
		"chain status for legacy scanned output " + summaryTxid + ":3 is unresolved",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("doctor output lacks %q: %s", want, out)
		}
	}
}

func TestWalletCLIShowsUnfundableDefaultOutputs(t *testing.T) {
	summary := settledSummary()
	summary.Unfundable = anvilwallet.UnfundableBalance{Count: 1, Satoshis: 895000}
	_, configPath := summaryNode(t, summary)
	out, _, code := runWallet(t, "", "-config", configPath)
	if code != 0 || !strings.Contains(out, "Unfundable:        895000 sats in 1 default-basket outputs") {
		t.Fatalf("code=%d out=%q", code, out)
	}
}
