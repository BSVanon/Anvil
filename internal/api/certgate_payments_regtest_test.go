//go:build certgate_regtest

// Run with: ANVIL_CERTGATE_REGTEST_BIN=<dir with bitcoind and bitcoin-cli>
// go test -tags certgate_regtest -run TestCertificatePaidRouteRegtestRevocation ./internal/api

package api

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/certgate"
	"github.com/BSVanon/Anvil/internal/spendwatch"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/bsv-blockchain/go-sdk/transaction/template/p2pkh"
)

// certRegtestRPC drives a local BSV Node regtest through bitcoin-cli, as the
// wallet package's regtest tests do.
type certRegtestRPC struct {
	cli  string
	args []string
}

func (r certRegtestRPC) call(ctx context.Context, args ...string) (string, error) {
	out, err := exec.CommandContext(ctx, r.cli, append(append([]string(nil), r.args...), args...)...).CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("regtest %s: %w: %s", args[0], err, out)
	}
	return strings.TrimSpace(string(out)), nil
}

func (r certRegtestRPC) require(t *testing.T, args ...string) string {
	t.Helper()
	out, err := r.call(t.Context(), args...)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func startCertRegtest(t *testing.T, bin string) certRegtestRPC {
	t.Helper()
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := listener.Addr().(*net.TCPAddr).Port
	_ = listener.Close()
	dir := t.TempDir()
	args := []string{"-regtest", "-datadir=" + dir, fmt.Sprintf("-rpcport=%d", port), "-rpcuser=regtest", "-rpcpassword=" + rand.Text()}
	r := certRegtestRPC{cli: filepath.Join(bin, "bitcoin-cli"), args: args}
	cmd := exec.Command(filepath.Join(bin, "bitcoind"), append(append([]string(nil), args...),
		"-server", "-rpcbind=127.0.0.1", "-listen=0", "-connect=0", "-dnsseed=0", "-discover=0",
		"-disablewallet", "-txindex=1", "-excessiveblocksize=128000000", "-maxstackmemoryusageconsensus=100000000",
		"-minminingtxfee=0.00000100", "-minrelaytxfee=0.00000100")...)
	logFile, err := os.Create(filepath.Join(dir, "bitcoind.log"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = logFile.Close() })
	cmd.Stdout, cmd.Stderr = logFile, logFile
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if _, err := r.call(ctx, "stop"); err != nil {
			_ = cmd.Process.Kill()
		}
		_ = cmd.Wait()
	})
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	info, err := r.call(ctx, "-rpcwait", "getblockchaininfo")
	if err != nil {
		t.Fatalf("node startup: %v", err)
	}
	var chain struct{ Chain string }
	if err := json.Unmarshal([]byte(info), &chain); err != nil || chain.Chain != "regtest" {
		t.Fatalf("unexpected chain %q: %v", chain.Chain, err)
	}
	return r
}

// Tx is the spend verifier's transaction source: the node's own copy.
func (r certRegtestRPC) Tx(ctx context.Context, txid string) (*transaction.Transaction, error) {
	raw, err := r.call(ctx, "getrawtransaction", txid)
	if err != nil {
		return nil, err
	}
	return transaction.NewTransactionFromHex(raw)
}

// TransactionHeight gives the spend verifier its script-rule height. Regtest
// heights are not mainnet-era heights, so both transactions, which the
// regtest node has already accepted, are checked under the current era's
// rules, as an unmined transaction is in production.
func (r certRegtestRPC) TransactionHeight(ctx context.Context, txid string, tx *transaction.Transaction) (uint32, error) {
	if tx == nil || tx.TxID().String() != txid {
		return 0, errors.New("transaction does not match its id")
	}
	if _, err := r.call(ctx, "getrawtransaction", txid); err != nil {
		return 0, err
	}
	return spendwatch.UnminedTransactionHeight, nil
}

// certRegtestSpentAPI is a regtest-backed provider for the production
// spend watcher: WhatsOnChain's spent-output endpoint,
// GET /tx/{txid}/{vout}/spent, answered from the node. gettxout (mempool
// included) still holding the output is unspent (404); otherwise the
// spender is found among the mempool and the last few blocks and named in
// WhatsOnChain's 200 shape.
func certRegtestSpentAPI(t *testing.T, rpc certRegtestRPC) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
		if len(parts) != 4 || parts[0] != "tx" || parts[3] != "spent" {
			http.Error(w, "bad path", http.StatusBadRequest)
			return
		}
		txid, vout := parts[1], parts[2]
		if out, err := rpc.call(r.Context(), "gettxout", txid, vout, "true"); err != nil {
			http.Error(w, "node", http.StatusInternalServerError)
			return
		} else if out != "" {
			http.Error(w, `{"error":"not found"}`, http.StatusNotFound)
			return
		}
		spender, vin, confirmed, err := certRegtestFindSpender(r.Context(), rpc, txid, vout)
		if err != nil {
			http.Error(w, "node", http.StatusInternalServerError)
			return
		}
		status := "unconfirmed"
		if confirmed {
			status = "confirmed"
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"txid":"%s","vin":%d,"status":"%s"}`, spender, vin, status)
	}))
	t.Cleanup(srv.Close)
	return srv
}

// certRegtestFindSpender finds the transaction spending txid:vout in the
// mempool or the last three blocks.
func certRegtestFindSpender(ctx context.Context, rpc certRegtestRPC, txid, vout string) (string, int, bool, error) {
	var mempool []string
	raw, err := rpc.call(ctx, "getrawmempool")
	if err != nil || json.Unmarshal([]byte(raw), &mempool) != nil {
		return "", 0, false, errors.New("mempool")
	}
	candidates := map[string]bool{}
	for _, id := range mempool {
		candidates[id] = false
	}
	heightText, err := rpc.call(ctx, "getblockcount")
	if err != nil {
		return "", 0, false, err
	}
	height, _ := strconv.Atoi(heightText)
	for h := height; h > height-3 && h >= 0; h-- {
		hash, err := rpc.call(ctx, "getblockhash", strconv.Itoa(h))
		if err != nil {
			return "", 0, false, err
		}
		var block struct{ Tx []string }
		raw, err := rpc.call(ctx, "getblock", hash, "1")
		if err != nil || json.Unmarshal([]byte(raw), &block) != nil {
			return "", 0, false, errors.New("block")
		}
		for _, id := range block.Tx {
			candidates[id] = true
		}
	}
	for id, confirmed := range candidates {
		tx, err := rpc.Tx(ctx, id)
		if err != nil {
			return "", 0, false, err
		}
		for i, input := range tx.Inputs {
			if input.SourceTXID != nil && input.SourceTXID.String() == txid && strconv.FormatUint(uint64(input.SourceTxOutIndex), 10) == vout {
				return id, i, confirmed, nil
			}
		}
	}
	return "", 0, false, errors.New("spender not found")
}

// Item 7: a real BRC-52 certificate whose revocation outpoint is a regtest
// coin admits a paid request; spending that coin, found by the production
// spend watcher's poll through a regtest-backed provider and verified by
// executing the spend against the node's copy of both transactions,
// revokes it, and the next gated request on the same session is refused
// before any payment step.
func TestCertificatePaidRouteRegtestRevocation(t *testing.T) {
	bin := os.Getenv("ANVIL_CERTGATE_REGTEST_BIN")
	if bin == "" {
		t.Fatal("the certgate_regtest tag needs ANVIL_CERTGATE_REGTEST_BIN pointing to local BSV Node binaries")
	}
	rpc := startCertRegtest(t, bin)
	key, _ := ec.NewPrivateKey()
	address, err := script.NewAddressFromPublicKey(key.PubKey(), false)
	if err != nil {
		t.Fatal(err)
	}
	var blocks []string
	if err := json.Unmarshal([]byte(rpc.require(t, "generatetoaddress", "101", address.AddressString)), &blocks); err != nil || len(blocks) != 101 {
		t.Fatalf("mine: %v %d", err, len(blocks))
	}
	var block struct{ Tx []string }
	if err := json.Unmarshal([]byte(rpc.require(t, "getblock", blocks[0], "1")), &block); err != nil || len(block.Tx) != 1 {
		t.Fatalf("first block = %+v %v", block, err)
	}
	coinbase, err := rpc.Tx(t.Context(), block.Tx[0])
	if err != nil {
		t.Fatal(err)
	}
	revocation := &transaction.Outpoint{Txid: *coinbase.TxID(), Index: 0}

	watcher := spendwatch.New(spendwatch.Config{
		WoCBase: certRegtestSpentAPI(t, rpc).URL, RequestGap: time.Millisecond, PollInterval: 200 * time.Millisecond,
		Verifier: certgate.SpendVerifier(rpc),
	})
	pollCtx, stopPoll := context.WithCancel(context.Background())
	t.Cleanup(stopPoll)
	go watcher.Run(pollCtx)
	h := newCertPaidHarness(t, certPaidOptions{paths: []string{"/status"}, sendCerts: true, spendWatcher: watcher, outpoint: revocation})
	h.gate.SetSpendVerifier(certgate.SpendVerifier(rpc))
	if got := h.fetch(t, "/status"); got.status != http.StatusOK || got.header.Get(headerBRC105Paid) != "5" {
		t.Fatalf("admitted paid request = %d %s", got.status, got.body)
	}
	if watcher.Len() != 1 {
		t.Fatal("the admission did not watch its revocation outpoint")
	}

	spend := transaction.NewTransaction()
	spend.AddInput(&transaction.TransactionInput{
		SourceTXID: coinbase.TxID(), SourceTxOutIndex: 0, SequenceNumber: 0xffffffff, SourceTransaction: coinbase,
	})
	lock, err := p2pkh.Lock(address)
	if err != nil {
		t.Fatal(err)
	}
	spend.AddOutput(&transaction.TransactionOutput{Satoshis: coinbase.Outputs[0].Satoshis - 1000, LockingScript: lock})
	unlock, err := p2pkh.Unlock(key, nil)
	if err != nil {
		t.Fatal(err)
	}
	spend.Inputs[0].UnlockingScriptTemplate = unlock
	if err := spend.Sign(); err != nil {
		t.Fatal(err)
	}
	if got := rpc.require(t, "sendrawtransaction", spend.Hex()); got != spend.TxID().String() {
		t.Fatalf("sendrawtransaction = %s", got)
	}
	revoked := make(chan string, 1)
	h.gate.OnRevoke("regtest", func(identity string) { revoked <- identity })
	select {
	case identity := <-revoked:
		if identity != h.identity {
			t.Fatalf("revoked identity %s, want %s", identity, h.identity)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("the verified regtest spend did not revoke the admission")
	}
	rpc.require(t, "generatetoaddress", "1", address.AddressString)
	if spent, _, err := watcher.Check(t.Context(), revocation.String()); err != nil || !spent {
		t.Fatalf("mined spend: spent=%v err=%v", spent, err)
	}

	creates, internalized := h.creates.Load(), h.internalized.Load()
	got := h.fetch(t, "/status")
	requireCoded(t, got, http.StatusForbidden, "ERR_CERTIFICATE_REVOKED")
	h.requireNoPaymentStep(t, got, creates, internalized)
	t.Logf("revocation outpoint %s spent by %s; next gated request %d %s; certgate %v",
		revocation, spend.TxID(), got.status, strconv.Quote(got.body), h.gate.Stats())
}
