package api

import (
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/BSVanon/Anvil/internal/capbox"
	"github.com/BSVanon/Anvil/internal/relay"
	"github.com/BSVanon/Anvil/internal/sidecar"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/stretchr/testify/require"
)

// step2Node is a node for one of the rows slice 7 step 2 opts in, behind the
// real handler chain: an in-process client, the node identity, the wallet
// whose next insertion can be left uncertain, and the row's side effect.
type step2Node struct {
	row     string
	client  *http.Client
	handler http.Handler
	base    string
	nodeHex string
	node    *sdk411InsertWallet
	srv     *Server
	// prepare maps a recorded step to this node (the queue's ID and its
	// one-use toll quote, an x-bsv-* header both transports sign alike).
	prepare func(sdk411Step, string) sdk411Step
	// quote is a fresh per-payment value prepare installs ("" when none).
	quote func() string
	// effects counts the side effects a paid request has: relays sent,
	// queue messages stored, paid side-car forwards.
	effects func() int
}

const step2RelayPrice = 7

func keepStep(s sdk411Step, _ string) sdk411Step { return s }
func noQuote() string                            { return "" }

// newStep2RelayNode is the SDK 4.1.1 replay node with the owner relay priced
// and its node-wide free allowance spent, so every relay request is paid.
func newStep2RelayNode(t *testing.T) *step2Node {
	t.Helper()
	f, node := newSDK411FixtureWith(t, func(c *ServerConfig) { c.EndpointPrices["/relay/q"] = step2RelayPrice })
	rel := relay.New(relay.Options{PriceSats: step2RelayPrice, MaxBodyBytes: 1 << 20, PerOwnerPerMinute: 100000,
		MaxInFlight: 16, FreePerAddressPerHour: 1, FreePerIdentityPerHour: 1, FreeNodePerHour: 1, PerHostPerMinute: 100000})
	f.srv.SetRelay(rel)
	f.srv.SetRelayAccess("open", nil)
	stub := newRelayStub(t, relayReply(http.StatusOK, http.Header{"Content-Type": {"text/plain"}}, "destination"))
	_, _, ok := rel.Admit("free-allowance", "free-allowance", relayTestDestination)
	require.True(t, ok, "the one free relay is spent")
	return &step2Node{row: "POST /relay/q", client: f.client, handler: f.srv.Handler(), base: "https://storage.invalid",
		nodeHex: f.nodeHex, node: node, srv: f.srv, prepare: keepStep, quote: noQuote,
		effects: func() int {
			stub.mu.Lock()
			defer stub.mu.Unlock()
			return len(stub.calls)
		}}
}

// newStep2QueueNode is a node with a live paid queue (node fee 10, no owner
// toll) behind the node's own optional BRC-31 chain, as production mounts it.
func newStep2QueueNode(t *testing.T) *step2Node {
	t.Helper()
	n, _ := newStep2TolledQueueNode(t, 0)
	return n
}

// newStep2TolledQueueNode is newStep2QueueNode with an owner toll of toll
// satoshis (when above 0, from a pool of eight items, one per quote), and
// the toll script of the latest quote.
func newStep2TolledQueueNode(t *testing.T, toll uint64) (*step2Node, func() string) {
	t.Helper()
	payeeHex := testPayeeScript(t)
	payee, err := hex.DecodeString(payeeHex)
	require.NoError(t, err)
	root, err := ec.NewPrivateKey()
	require.NoError(t, err)
	toolbox := newBRC105ToolboxWallet(t, root)
	nodeHex := hex.EncodeToString(root.PubKey().Compressed())
	srv, _ := buildTestServerBRC31WithIdentity(t, nodeHex, toolbox, nil)
	store := newQueueTestStore(t, capbox.Options{TollForbiddenScript: payee})
	srv.SetQueues(store)
	gate := NewPaymentGate(PaymentGateConfig{PriceSats: 10, PayeeScriptHex: payeeHex, Wallet: toolbox, DataDir: t.TempDir()})
	t.Cleanup(gate.close)
	gate.offerChecks = srv
	srv.paymentGate = gate
	node := &sdk411InsertWallet{Interface: gate.brc105.wallet}
	gate.brc105.wallet = node
	_, owner, _ := newKeyWallet(t)
	mode := capbox.ModePaid
	options := capbox.QueueOptions{Mode: &mode, TollSats: &toll}
	if toll > 0 {
		var items [][]byte
		for i := 1; i <= 8; i++ {
			items = append(items, apiTollItem(i))
		}
		pool, err := store.CreatePool(owner)
		require.NoError(t, err)
		_, err = store.PublishItems(owner, pool.ID, items)
		require.NoError(t, err)
		options.TollPoolID = &pool.ID
	}
	tollScript := ""
	view, _, err := store.Create(owner, options)
	require.NoError(t, err)
	handler := srv.Handler()
	client := &http.Client{Transport: adminHandlerTransport{handler: handler}}
	quote := func() string {
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/q/"+view.ID+"/quote", nil))
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		var answer struct {
			QuoteID string `json:"quote_id"`
			Script  string `json:"locking_script_hex"`
		}
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &answer))
		tollScript = answer.Script
		return answer.QuoteID
	}
	return &step2Node{row: "POST /q/{id}", client: client, handler: handler, base: "https://storage.invalid", nodeHex: nodeHex,
		node: node, srv: srv, quote: quote,
		prepare: func(s sdk411Step, quoteID string) sdk411Step {
			out := s
			out.Target = strings.Replace(s.Target, "/q/"+sdk411QueueID, "/q/"+view.ID, 1)
			out.Headers = map[string]string{}
			for name, value := range s.Headers {
				out.Headers[name] = value
			}
			if quoteID != "" {
				out.Headers[strings.ToLower(queueQuoteAuthHeader)] = quoteID
			}
			return out
		},
		effects: func() int {
			stored, err := srv.msgStore.List(owner, capbox.DefaultMessageBox)
			require.NoError(t, err)
			for _, message := range stored {
				if toll > 0 {
					require.NotNil(t, message.Toll, "a toll queue's message carries its toll receipt")
					require.EqualValues(t, toll, message.Toll.Satoshis)
				}
			}
			return len(stored)
		}}, func() string { return tollScript }
}

// newStep2SidecarNode is the paid side-car node with entry x on every method:
// a fixed price of 410, or (dynamic) a side-car that quotes 50 up to 100.
func newStep2SidecarNode(t *testing.T, dynamic bool) (*step2Node, *paidSidecarFixture) {
	t.Helper()
	configure := func(e *sidecar.Entry) {
		e.Methods = []string{http.MethodGet, http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete}
		e.PriceSats = 410
	}
	var reply func(http.ResponseWriter, sidecarCall)
	row := "* /svc/{name}/... fixed price"
	if dynamic {
		fixed := configure
		configure = func(e *sidecar.Entry) { fixed(e); e.PriceSats = 0; dynamicPricing(100)(e) }
		reply, row = quoting("50"), "* /svc/{name}/... pricing=sidecar"
	}
	// A row replays every vector through one BRC-31 session, past the
	// default messagebox burst of 40.
	sf := newPaidSidecarFixtureWithConfig(t, configure, reply, func(c *ServerConfig) {
		c.MessageboxRateLimit, c.MessageboxRateBurst = 1000, 2000
	})
	node := &sdk411InsertWallet{Interface: sf.srv.paymentGate.brc105.wallet}
	sf.srv.paymentGate.brc105.wallet = node
	return &step2Node{row: row, client: sf.client, handler: sf.srv.Handler(), base: "https://storage.invalid", nodeHex: sf.nodeHex,
		node: node, srv: sf.srv, prepare: keepStep, quote: noQuote,
		effects: func() int {
			paid := 0
			for _, call := range sf.stub.recorded() {
				if call.header.Get(sidecar.HeaderPaymentAccepted) == "true" {
					paid++
				}
			}
			return paid
		}}, sf
}

// newStep2Nodes is one node per step-2 row, keyed by its binding-table row.
func newStep2Nodes(t *testing.T) map[string]*step2Node {
	t.Helper()
	fixed, _ := newStep2SidecarNode(t, false)
	dynamic, _ := newStep2SidecarNode(t, true)
	nodes := map[string]*step2Node{}
	for _, n := range []*step2Node{newStep2RelayNode(t), newStep2QueueNode(t), fixed, dynamic} {
		nodes[n.row] = n
	}
	return nodes
}

func (n *step2Node) sdkClient(t *testing.T, payer *brc105BuildingWallet) *sdk411Client {
	t.Helper()
	return newSDK411Client(t, payer, n.client, n.base, n.nodeHex)
}

// step2Vectors are the corpus vectors of the step-2 rows on transport.
func step2Vectors(t *testing.T, transport string) []sdk411Vector {
	t.Helper()
	var out []sdk411Vector
	for _, v := range readSDK411Corpus(t).Vectors {
		switch v.Row {
		case "POST /relay/q", "POST /q/{id}", "* /svc/{name}/... fixed price", "* /svc/{name}/... pricing=sidecar":
			if v.Transport == transport {
				out = append(out, v)
			}
		}
	}
	return out
}
