package api

import (
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/capbox"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	bsvscript "github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/bsv-blockchain/go-sdk/transaction/template/p2pkh"
	"github.com/bsv-blockchain/go-sdk/wallet"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/brc29"
)

func apiTollScript(t *testing.T) []byte {
	t.Helper()
	key, err := ec.NewPrivateKey()
	if err != nil {
		t.Fatal(err)
	}
	address, err := bsvscript.NewAddressFromPublicKey(key.PubKey(), true)
	if err != nil {
		t.Fatal(err)
	}
	locking, err := p2pkh.Lock(address)
	if err != nil {
		t.Fatal(err)
	}
	return []byte(*locking)
}

// apiTollItem is the n-th distinct BRC-29 key ID pool item.
func apiTollItem(n int) []byte {
	b := func(s string) string { return base64.StdEncoding.EncodeToString([]byte(s)) }
	return []byte(b(fmt.Sprintf("prefix-%d", n)) + " " + b(fmt.Sprintf("suffix-%d", n)))
}

// apiDerivedToll is the script the node derives for the owner (a public key
// in hex) from a key ID item: BRC-29 with the anyone key as sender.
func apiDerivedToll(t *testing.T, owner string, item []byte) []byte {
	t.Helper()
	parts := strings.Split(string(item), " ")
	pub, err := ec.PublicKeyFromString(owner)
	if err != nil {
		t.Fatal(err)
	}
	anyonePriv, _ := wallet.AnyoneKey()
	script, err := brc29.LockForCounterparty(anyonePriv, brc29.KeyID{
		DerivationPrefix: parts[0], DerivationSuffix: parts[1],
	}, pub)
	if err != nil {
		t.Fatal(err)
	}
	return []byte(*script)
}

func paidQueueRig(t *testing.T) (*queueRig, string) {
	t.Helper()
	payee := testPayeeScript(t)
	gate := NewPaymentGate(PaymentGateConfig{
		PriceSats: 10, PayeeScriptHex: payee, ARCClient: mockARCServer(t), DataDir: t.TempDir(),
	})
	t.Cleanup(gate.close)
	q := newQueueRig(t, capbox.Options{}, func(s *Server) { s.paymentGate = gate })
	return q, payee
}

func createTollPoolForWallet(t *testing.T, q *queueRig, ownerWallet wallet.Interface, items ...[]byte) string {
	t.Helper()
	out, code := authPost(t, ownerWallet, q.ts.URL+"/pools/create", map[string]any{})
	pool, _ := out["pool"].(map[string]any)
	id, _ := pool["id"].(string)
	if code != http.StatusOK || id == "" {
		t.Fatalf("pool create = %d %v", code, out)
	}
	if len(items) > 0 {
		encoded := make([]string, len(items))
		for i, item := range items {
			encoded[i] = base64.StdEncoding.EncodeToString(item)
		}
		out, code = authPost(t, ownerWallet, q.ts.URL+"/pools/publish", map[string]any{"pool": id, "items": encoded})
		if code != http.StatusOK {
			t.Fatalf("pool publish = %d %v", code, out)
		}
	}
	return id
}

func quoteQueue(t *testing.T, q *queueRig, id string) map[string]any {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, q.ts.URL+"/q/"+id+"/quote", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var out map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatal(err)
	}
	out["_status"] = float64(resp.StatusCode)
	return out
}

func TestPaidQueueDirectPaymentChecksNodeFeeAndOwnerToll(t *testing.T) {
	q, nodeScript := paidQueueRig(t)
	_, _, owner := newKeyWallet(t)
	wrongScript := hex.EncodeToString(apiTollScript(t))
	pool := createTollPoolForWallet(t, q, owner, apiTollItem(1), apiTollItem(2), apiTollItem(3))
	id, secret := q.create(t, owner, map[string]any{
		"mode": capbox.ModePaid, "toll_sats": 25, "toll_pool_id": pool,
	})
	if secret != "" {
		t.Fatal("paid queue returned a capability secret")
	}

	quote := quoteQueue(t, q, id)
	quoteID, _ := quote["quote_id"].(string)
	quotedScript, _ := quote["locking_script_hex"].(string)
	if quote["_status"] != float64(http.StatusOK) || quote["node_fee_sats"] != float64(10) ||
		quote["toll_sats"] != float64(25) || quoteID == "" || quotedScript == "" {
		t.Fatalf("quote = %v", quote)
	}

	q.send(t, id, "", "unpaid", map[string]string{queueQuoteHeader: quoteID}).codeIs(t, http.StatusPaymentRequired, "ERR_PAYMENT_REQUIRED")
	q.send(t, id, "", "under", map[string]string{
		queueQuoteHeader: quoteID,
		HeaderBSVPayment: signedEFPaying(t, paidOut{nodeScript, 10}, paidOut{quotedScript, 24}),
	}).codeIs(t, http.StatusPaymentRequired, "ERR_TOLL_PAYMENT_REQUIRED")
	q.send(t, id, "", "wrong", map[string]string{
		queueQuoteHeader: quoteID,
		HeaderBSVPayment: signedEFPaying(t, paidOut{nodeScript, 10}, paidOut{wrongScript, 25}),
	}).codeIs(t, http.StatusPaymentRequired, "ERR_TOLL_PAYMENT_REQUIRED")
	q.send(t, id, "", "split", map[string]string{
		queueQuoteHeader: quoteID,
		HeaderBSVPayment: signedEFPaying(t, paidOut{nodeScript, 10}, paidOut{quotedScript, 13}, paidOut{quotedScript, 12}),
	}).codeIs(t, http.StatusPaymentRequired, "ERR_TOLL_PAYMENT_REQUIRED")
	accepted := q.send(t, id, "", "paid", map[string]string{
		queueQuoteHeader: quoteID,
		HeaderBSVPayment: signedEFPaying(t, paidOut{nodeScript, 10}, paidOut{quotedScript, 25}),
	})
	if accepted.code != http.StatusOK {
		t.Fatalf("paid send = %d %s", accepted.code, accepted.body)
	}
	q.send(t, id, "", "replay", map[string]string{
		queueQuoteHeader: quoteID,
		HeaderBSVPayment: signedEFPaying(t, paidOut{nodeScript, 10}, paidOut{quotedScript, 25}),
	}).codeIs(t, http.StatusConflict, "ERR_TOLL_QUOTE_USED")
}

func TestPaidQueueWithoutOwnerTollStillRequiresNodeFee(t *testing.T) {
	q, nodeScript := paidQueueRig(t)
	_, _, owner := newKeyWallet(t)
	id, _ := q.create(t, owner, map[string]any{"mode": capbox.ModePaid})
	quote := quoteQueue(t, q, id)
	if quote["locking_script_hex"] != nil || quote["toll_sats"] != float64(0) {
		t.Fatalf("no-toll quote = %v", quote)
	}
	q.send(t, id, "", "free", map[string]string{queueQuoteHeader: quote["quote_id"].(string)}).
		codeIs(t, http.StatusPaymentRequired, "ERR_PAYMENT_REQUIRED")
	paid := q.send(t, id, "", "node-paid", map[string]string{
		queueQuoteHeader: quote["quote_id"].(string), HeaderBSVPayment: signedEFPaying(t, paidOut{nodeScript, 10}),
	})
	if paid.code != http.StatusOK {
		t.Fatalf("node-paid send = %d %s", paid.code, paid.body)
	}
}

func TestTollQuoteEmptyPoolAndCORS(t *testing.T) {
	q, _ := paidQueueRig(t)
	_, _, owner := newKeyWallet(t)
	pool := createTollPoolForWallet(t, q, owner)
	id, _ := q.create(t, owner, map[string]any{
		"mode": capbox.ModePaid, "toll_sats": 1, "toll_pool_id": pool,
	})
	quote := quoteQueue(t, q, id)
	if quote["_status"] != float64(http.StatusConflict) || quote["code"] != "ERR_TOLL_POOL_EMPTY" {
		t.Fatalf("empty quote = %v", quote)
	}
	req, _ := http.NewRequest(http.MethodOptions, q.ts.URL+"/q/"+id+"/quote", nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	allowed := resp.Header.Get("Access-Control-Allow-Headers")
	if resp.StatusCode != http.StatusNoContent || !strings.Contains(allowed, queueQuoteHeader) || !strings.Contains(allowed, HeaderBSVPayment) {
		t.Fatalf("preflight = %d headers=%q", resp.StatusCode, allowed)
	}
}

func TestAcceptedPaymentReceiptsExposeTransactionOutputsForTolls(t *testing.T) {
	nodeHex, tollHex := testPayeeScript(t), hex.EncodeToString(apiTollScript(t))
	node, _ := hex.DecodeString(nodeHex)
	toll, _ := hex.DecodeString(tollHex)
	nodeLock, tollLock := bsvscript.Script(node), bsvscript.Script(toll)
	tx := transaction.NewTransaction()
	tx.AddOutput(&transaction.TransactionOutput{Satoshis: 10, LockingScript: &nodeLock})
	tx.AddOutput(&transaction.TransactionOutput{Satoshis: 25, LockingScript: &tollLock})

	receipts := map[string]*X402Receipt{
		"BRC-105": brc105Receipt("tx", 10, tx),
		"BRC-121": brc121Receipt(&brc121Payment{tx: tx, sats: 10}, time.Unix(1, 0)),
		"direct":  {outputs: paidOutputs(tx), indexed: indexedPaidOutputs(tx), totals: paidTotals(tx)},
	}
	for method, receipt := range receipts {
		if receipt.outputs[string(toll)] != 25 || receipt.outputs[string(node)] != 10 {
			t.Errorf("%s receipt outputs = %v", method, receipt.outputs)
		}
		if len(receipt.indexed) != 2 || receipt.indexed[0].index != 0 || receipt.indexed[1].index != 1 {
			t.Errorf("%s indexed outputs = %+v", method, receipt.indexed)
		}
		if method == "BRC-105" && (receipt.nodeCoverage != 10 || receipt.nodeOutput == nil || *receipt.nodeOutput != 0) {
			t.Errorf("BRC-105 node coverage = %d output=%v", receipt.nodeCoverage, receipt.nodeOutput)
		}
	}
}

func TestTollQuoteCapacityErrorHasRetryAfter(t *testing.T) {
	s := &Server{}
	w := httptest.NewRecorder()
	s.writeQueueQuoteError(w, &capbox.QuoteLimitedError{RetryAfter: 60})
	if w.Code != http.StatusTooManyRequests || w.Header().Get("Retry-After") != "60" {
		t.Fatalf("response = %d Retry-After=%q body=%s", w.Code, w.Header().Get("Retry-After"), w.Body.String())
	}
	if !strings.Contains(w.Body.String(), `"code":"ERR_RATE_LIMITED"`) {
		t.Fatalf("body = %s", w.Body.String())
	}
}
