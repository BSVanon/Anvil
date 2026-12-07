package v3engine

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/BSVanon/Anvil/internal/overlay/federation"
	"github.com/BSVanon/Anvil/internal/overlay/lookupguard"
	"github.com/BSVanon/Anvil/internal/overlay/overlaytest"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-sdk/overlay"
	"github.com/bsv-blockchain/go-sdk/overlay/lookup"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/bsv-blockchain/go-sdk/transaction/template/pushdrop"
	"github.com/bsv-blockchain/go-sdk/wallet"
	"github.com/syndtr/goleveldb/leveldb"
)

// keyWallet gives pushdrop.Lock the two wallet methods it uses, backed by a
// real BRC-42 ProtoWallet.
type keyWallet struct {
	wallet.Interface
	pw *wallet.Wallet
}

func (w keyWallet) GetPublicKey(ctx context.Context, a wallet.GetPublicKeyArgs, o string) (*wallet.GetPublicKeyResult, error) {
	return w.pw.GetPublicKey(ctx, a, o)
}

func (w keyWallet) CreateSignature(ctx context.Context, a wallet.CreateSignatureArgs, o string) (*wallet.CreateSignatureResult, error) {
	return w.pw.CreateSignature(ctx, a, o)
}

type adNode struct {
	priv *ec.PrivateKey
	pd   pushdrop.PushDrop
}

func newAdNode(t *testing.T) adNode {
	t.Helper()
	priv, err := ec.NewPrivateKey()
	if err != nil {
		t.Fatal(err)
	}
	pw, err := wallet.NewWallet(priv)
	if err != nil {
		t.Fatal(err)
	}
	return adNode{priv: priv, pd: pushdrop.PushDrop{Wallet: keyWallet{pw: pw}}}
}

func (n adNode) identityHex() string { return n.priv.PubKey().ToDERHex() }

// advertise submits one SHIP or SLAP advertisement the way the canonical
// advertiser builds it (anyone counterparty, forSelf, signed) and returns its
// transaction. sats only varies the txid.
func (n adNode) advertise(t *testing.T, eng *engine.Engine, protocol overlay.Protocol, domain, name string, sats uint64) *transaction.Transaction {
	t.Helper()
	lock, err := n.pd.Lock(context.Background(),
		[][]byte{[]byte(protocol), n.priv.PubKey().Compressed(), []byte(domain), []byte(name)},
		wallet.Protocol{SecurityLevel: wallet.SecurityLevelEveryAppAndCounterparty, Protocol: string(protocol.ID())},
		"1", wallet.Counterparty{Type: wallet.CounterpartyTypeAnyone}, true, true, pushdrop.LockBefore)
	if err != nil {
		t.Fatalf("lock: %v", err)
	}
	tx := overlaytest.SpendingTx(t, &transaction.TransactionOutput{LockingScript: lock, Satoshis: sats})
	topic := "tm_ship"
	if protocol == overlay.ProtocolSLAP {
		topic = "tm_slap"
	}
	steak, err := eng.Submit(context.Background(),
		overlay.TaggedBEEF{Beef: encodeFixtureBEEF(t, tx, true), Topics: []string{topic}},
		engine.SubmitModeHistorical, nil)
	if err != nil {
		t.Fatalf("submit %s ad: %v", protocol, err)
	}
	if inst := steak[topic]; inst == nil || len(inst.OutputsToAdmit) != 1 {
		t.Fatalf("%s advertisement not admitted: %+v", protocol, steak)
	}
	return tx
}

func lookupServer(t *testing.T) (*httptest.Server, *engine.Engine, *leveldb.DB) {
	t.Helper()
	eng, db := newTestEngine(t)
	mux := http.NewServeMux()
	NewHandlers(eng).Register(mux, nil)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv, eng, db
}

func postJSONLookup(t *testing.T, url, service, query string) (*http.Response, []byte) {
	t.Helper()
	body, _ := json.Marshal(map[string]any{"service": service, "query": json.RawMessage(query)})
	resp, err := http.Post(url+"/lookup", "application/json", bytes.NewReader(body))
	if err != nil {
		t.Fatalf("POST /lookup: %v", err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("POST /lookup %s: %d %s", service, resp.StatusCode, raw)
	}
	return resp, raw
}

func decodeAnswer(t *testing.T, raw []byte) (string, []lookup.OutputListItem) {
	t.Helper()
	var a struct {
		Type    string                  `json:"type"`
		Outputs []lookup.OutputListItem `json:"outputs"`
	}
	if err := json.Unmarshal(raw, &a); err != nil {
		t.Fatalf("answer is not JSON: %v: %s", err, raw)
	}
	return a.Type, a.Outputs
}

// advertisedFields decodes the PushDrop at an answered output.
func advertisedFields(t *testing.T, item lookup.OutputListItem) []string {
	t.Helper()
	tx, err := transaction.NewTransactionFromBEEF(item.Beef)
	if err != nil {
		t.Fatalf("answered beef does not decode: %v", err)
	}
	if int(item.OutputIndex) >= len(tx.Outputs) {
		t.Fatalf("outputIndex %d past the transaction's %d outputs", item.OutputIndex, len(tx.Outputs))
	}
	decoded := pushdrop.Decode(tx.Outputs[item.OutputIndex].LockingScript)
	if decoded == nil || len(decoded.Fields) != 5 {
		t.Fatalf("outputIndex %d is not a five-field PushDrop: %+v", item.OutputIndex, decoded)
	}
	fields := make([]string, 4)
	for i := range fields {
		fields[i] = string(decoded.Fields[i])
	}
	return fields
}

// TestShipSlapLookup_AnswersAsOutputList is the shape contract: ls_ship and
// ls_slap answer type output-list, every beef decodes, and outputIndex points
// at the SHIP or SLAP PushDrop with the advertised fields.
func TestShipSlapLookup_AnswersAsOutputList(t *testing.T) {
	srv, eng, _ := lookupServer(t)
	node := newAdNode(t)
	node.advertise(t, eng, overlay.ProtocolSHIP, "https://host-a.test", "tm_demo", 1)
	node.advertise(t, eng, overlay.ProtocolSLAP, "https://host-a.test", "ls_demo", 2)

	for _, tc := range []struct {
		service, query, protocol, name string
	}{
		{"ls_ship", `{"topics":["tm_demo"]}`, "SHIP", "tm_demo"},
		{"ls_slap", `{"service":"ls_demo"}`, "SLAP", "ls_demo"},
	} {
		_, raw := postJSONLookup(t, srv.URL, tc.service, tc.query)
		typ, outputs := decodeAnswer(t, raw)
		if typ != "output-list" {
			t.Fatalf("%s answered type %q, want output-list: %s", tc.service, typ, raw)
		}
		if len(outputs) != 1 {
			t.Fatalf("%s answered %d outputs, want 1: %s", tc.service, len(outputs), raw)
		}
		got := advertisedFields(t, outputs[0])
		// Field 1 is the 33-byte compressed identity key, as raw bytes.
		want := []string{tc.protocol, string(node.priv.PubKey().Compressed()), "https://host-a.test", tc.name}
		for i := range want {
			if got[i] != want[i] {
				t.Fatalf("%s field %d = %q, want %q", tc.service, i, got[i], want[i])
			}
		}
	}
}

// TestShipSlapLookup_FindAllAnswersAsOutputList covers the findAll string
// query, which the library answers without parsing an object.
func TestShipSlapLookup_FindAllAnswersAsOutputList(t *testing.T) {
	srv, eng, _ := lookupServer(t)
	node := newAdNode(t)
	node.advertise(t, eng, overlay.ProtocolSHIP, "https://host-a.test", "tm_demo", 1)
	_, raw := postJSONLookup(t, srv.URL, "ls_ship", `"findAll"`)
	typ, outputs := decodeAnswer(t, raw)
	if typ != "output-list" || len(outputs) != 1 {
		t.Fatalf("findAll answered type %q with %d outputs: %s", typ, len(outputs), raw)
	}
}

// TestShipSlapLookup_ResolverReadsHosts round-trips the go-sdk lookup
// resolver, which reads only output-list answers, against the node.
func TestShipSlapLookup_ResolverReadsHosts(t *testing.T) {
	srv, eng, _ := lookupServer(t)
	node := newAdNode(t)
	node.advertise(t, eng, overlay.ProtocolSHIP, "https://host-a.test", "tm_demo", 1)
	node.advertise(t, eng, overlay.ProtocolSHIP, "https://host-b.test", "tm_demo", 2)

	resolver := lookup.NewLookupResolver(&lookup.LookupResolver{
		HostOverrides: map[string][]string{"ls_ship": {srv.URL}},
	})
	query, _ := json.Marshal(map[string]any{"topics": []string{"tm_demo"}})
	answer, err := resolver.Query(context.Background(), &lookup.LookupQuestion{Service: "ls_ship", Query: query})
	if err != nil {
		t.Fatalf("resolver query: %v", err)
	}
	if answer.Type != lookup.AnswerTypeOutputList || len(answer.Outputs) != 2 {
		t.Fatalf("resolver got type %q with %d outputs, want output-list with 2", answer.Type, len(answer.Outputs))
	}
	hosts := map[string]bool{}
	for _, output := range answer.Outputs {
		hosts[advertisedFields(t, *output)[2]] = true
	}
	if !hosts["https://host-a.test"] || !hosts["https://host-b.test"] {
		t.Fatalf("resolver did not read both hosts: %v", hosts)
	}
}

// TestShipSlapLookup_RecordWithoutBeefIsNotReturned: an indexed record whose
// BEEF is not stored drops out of the answer, as in the canonical engine.
func TestShipSlapLookup_RecordWithoutBeefIsNotReturned(t *testing.T) {
	srv, eng, db := lookupServer(t)
	node := newAdNode(t)
	node.advertise(t, eng, overlay.ProtocolSHIP, "https://host-a.test", "tm_demo", 1)
	orphan := strings.Repeat("ab", 32)
	if err := federation.NewSHIPStorage(db).StoreSHIPRecord(context.Background(), orphan, 0, node.identityHex(), "https://orphan.test", "tm_demo"); err != nil {
		t.Fatal(err)
	}
	_, raw := postJSONLookup(t, srv.URL, "ls_ship", `{"topics":["tm_demo"]}`)
	typ, outputs := decodeAnswer(t, raw)
	if typ != "output-list" || len(outputs) != 1 {
		t.Fatalf("want one hydrated output, got type %q with %d: %s", typ, len(outputs), raw)
	}
	if got := advertisedFields(t, outputs[0])[2]; got != "https://host-a.test" {
		t.Fatalf("the record with no BEEF was answered: host %q", got)
	}
}

// TestShipSlapLookup_DuplicateTupleAnswersNewest: the storage keeps every
// admitted advertisement by outpoint, so two for the same (identity key,
// domain, topic) are both stored; the answer lists the newest only, as the
// canonical store keeps one record per tuple.
func TestShipSlapLookup_DuplicateTupleAnswersNewest(t *testing.T) {
	srv, eng, db := lookupServer(t)
	node := newAdNode(t)
	node.advertise(t, eng, overlay.ProtocolSHIP, "https://host-a.test", "tm_demo", 1)
	newest := node.advertise(t, eng, overlay.ProtocolSHIP, "https://host-a.test", "tm_demo", 2)
	node.advertise(t, eng, overlay.ProtocolSHIP, "https://host-a.test", "tm_other", 3)

	stored, err := federation.NewSHIPStorage(db).FindAll(context.Background(), nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(stored) != 3 {
		t.Fatalf("storage holds %d SHIP records, want 3 (duplicates are stored): %+v", len(stored), stored)
	}

	_, raw := postJSONLookup(t, srv.URL, "ls_ship", `"findAll"`)
	typ, outputs := decodeAnswer(t, raw)
	if typ != "output-list" || len(outputs) != 2 {
		t.Fatalf("want 2 outputs (one per tuple), got type %q with %d: %s", typ, len(outputs), raw)
	}
	seen := map[string]string{}
	for _, output := range outputs {
		tx, err := transaction.NewTransactionFromBEEF(output.Beef)
		if err != nil {
			t.Fatal(err)
		}
		seen[advertisedFields(t, output)[3]] = tx.TxID().String()
	}
	if seen["tm_demo"] != newest.TxID().String() {
		t.Fatalf("the duplicate answered %s, want the newest %s", seen["tm_demo"], newest.TxID())
	}
	if seen["tm_other"] == "" {
		t.Fatalf("the distinct tuple tm_other is missing: %v", seen)
	}
}

// TestShipSlapLookup_ReferencesWithoutBeefHydrateToAnEmptyList: indexed
// references that hydrate to nothing leave an empty output-list, not an error.
func TestShipSlapLookup_ReferencesWithoutBeefHydrateToAnEmptyList(t *testing.T) {
	_, eng, db := lookupServer(t)
	store := federation.NewSHIPStorage(db)
	for i := 0; i < 25; i++ {
		txid := strings.Repeat("0", 60) + strconv.FormatInt(int64(0x1000+i), 16)
		if err := store.StoreSHIPRecord(context.Background(), txid, 0, "02aa", "https://h"+strconv.Itoa(i)+".test", "tm_demo"); err != nil {
			t.Fatal(err)
		}
	}
	q, _ := json.Marshal(map[string]any{"topics": []string{"tm_demo"}})
	result, err := lookupguard.Lookup(context.Background(), eng, &lookup.LookupQuestion{Service: "ls_ship", Query: q}, 0)
	if err != nil {
		t.Fatal(err)
	}
	answer := result.Answer
	if answer.Type != lookup.AnswerTypeOutputList || len(answer.Outputs) != 0 {
		t.Fatalf("25 records with no stored BEEF must hydrate to an empty output-list, got %q with %d", answer.Type, len(answer.Outputs))
	}
}
