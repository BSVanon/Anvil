package api

import (
	"encoding/hex"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/capbox"
	"github.com/bsv-blockchain/go-bsv-middleware/pkg/middleware"
	"github.com/bsv-blockchain/go-sdk/auth"
	authhttp "github.com/bsv-blockchain/go-sdk/auth/clients/authhttp"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/bsv-blockchain/go-sdk/wallet"
)

func newQueueRigWithIdentity(t *testing.T, identity string, nodeWallet wallet.Interface, opts capbox.Options) *queueRig {
	t.Helper()
	srv, _ := buildTestServerBRC31WithIdentity(t, identity, nodeWallet, nil)
	clock := &queueTestClock{now: time.Unix(1_800_000_000, 0)}
	if opts.Now == nil {
		opts.Now = clock.Now
	}
	store := newQueueTestStore(t, opts)
	srv.SetQueues(store)
	srv.brc31PaidAuth = nil
	authMW := middleware.NewAuth(nodeWallet,
		middleware.WithAuthAllowUnauthenticated(),
		middleware.WithAuthSessionManager(auth.NewSessionManager()),
	)
	ts := httptest.NewServer(authMW.HTTPHandler(srv.Handler()))
	t.Cleanup(ts.Close)
	return &queueRig{srv: srv, ts: ts, store: store, clock: clock}
}

func TestBRC121QuoteThenSendDeliversExactlyOneMessage(t *testing.T) {
	fixture := newBRC121Fix(t, 10)
	payee, err := hex.DecodeString(fixture.pg.payeeScriptHex)
	if err != nil {
		t.Fatal(err)
	}
	q := newQueueRig(t, capbox.Options{TollForbiddenScript: payee}, func(s *Server) {
		s.paymentGate = fixture.pg
	})
	_, owner, ownerWallet := newKeyWallet(t)
	item := apiTollItem(1)
	toll := apiDerivedToll(t, owner, item)
	pool := createTollPoolForWallet(t, q, ownerWallet, item)
	id, _ := q.create(t, ownerWallet, map[string]any{
		"mode": capbox.ModePaid, "toll_sats": float64(25), "toll_pool_id": pool,
	})
	quote := quoteQueue(t, q, id)
	if quote["_status"] != float64(http.StatusOK) || quote["locking_script_hex"] != hex.EncodeToString(toll) {
		t.Fatalf("quote = %v", quote)
	}
	headers := fixture.payment(t, 10, brc121Pay{
		extra: []paidOut{{script: hex.EncodeToString(toll), sats: 25}},
	})
	headers[queueQuoteHeader] = quote["quote_id"].(string)
	answer := q.send(t, id, "", "brc-121 delivered", headers)
	if answer.code != http.StatusOK {
		t.Fatalf("send = %d %s", answer.code, answer.body)
	}
	assertOneTollDelivery(t, q, owner, "brc-121 delivered")
}

func TestBRC105QuoteThenSendDeliversExactlyOneMessage(t *testing.T) {
	payeeHex := testPayeeScript(t)
	payee, err := hex.DecodeString(payeeHex)
	if err != nil {
		t.Fatal(err)
	}
	root, err := ec.NewPrivateKey()
	if err != nil {
		t.Fatal(err)
	}
	node := newBRC105ToolboxWallet(t, root)
	q := newQueueRigWithIdentity(t, hex.EncodeToString(root.PubKey().Compressed()), node,
		capbox.Options{TollForbiddenScript: payee})
	gate := NewPaymentGate(PaymentGateConfig{
		PriceSats: 10, PayeeScriptHex: payeeHex, Wallet: node, DataDir: t.TempDir(),
	})
	t.Cleanup(gate.close)
	q.srv.paymentGate = gate
	_, owner, ownerWallet := newKeyWallet(t)
	item := apiTollItem(1)
	toll := apiDerivedToll(t, owner, item)
	pool, err := q.store.CreatePool(owner)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := q.store.PublishItems(owner, pool.ID, [][]byte{item}); err != nil {
		t.Fatal(err)
	}
	mode, tollSats, poolID := capbox.ModePaid, uint64(25), pool.ID
	view, _, err := q.store.Create(owner, capbox.QueueOptions{
		Mode: &mode, TollSats: &tollSats, TollPoolID: &poolID,
	})
	if err != nil {
		t.Fatal(err)
	}
	id := view.ID
	quote := quoteQueue(t, q, id)
	if quote["_status"] != float64(http.StatusOK) || quote["locking_script_hex"] != hex.EncodeToString(toll) {
		t.Fatalf("quote = %v", quote)
	}
	clientWallet := &brc105BuildingWallet{
		Interface: ownerWallet, payer: newBRC121Payer(), mode: brc105BuiltValid,
		extra: []paidOut{{script: hex.EncodeToString(toll), sats: 25}},
	}
	client := authhttp.New(clientWallet, authhttp.WithoutLogging())
	resp, err := client.Fetch(t.Context(), q.ts.URL+"/q/"+id, &authhttp.SimplifiedFetchRequestOptions{
		Method: http.MethodPost, Body: []byte("brc-105 delivered"), Headers: map[string]string{
			"Content-Type": "text/plain", queueQuoteAuthHeader: quote["quote_id"].(string),
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("send = %d %s", resp.StatusCode, body)
	}
	assertOneTollDelivery(t, q, owner, "brc-105 delivered")
}

func assertOneTollDelivery(t *testing.T, q *queueRig, owner, body string) {
	t.Helper()
	stored, err := q.srv.msgStore.List(owner, capbox.DefaultMessageBox)
	if err != nil {
		t.Fatal(err)
	}
	if len(stored) != 1 || stored[0].Body != body {
		t.Fatalf("stored messages = %+v", stored)
	}
	if stored[0].Toll == nil || stored[0].Toll.Satoshis != 25 || len(stored[0].Toll.TxID) != 64 ||
		stored[0].Toll.SenderIdentityKey == "" {
		t.Fatalf("delivered message has no toll receipt: %+v", stored[0].Toll)
	}
}
