package api

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/BSVanon/Anvil/internal/chainnet"
	"github.com/BSVanon/Anvil/internal/headers"
	"github.com/BSVanon/Anvil/internal/netguard"
	"github.com/BSVanon/Anvil/internal/store"
	"github.com/BSVanon/Anvil/internal/testlog"
	"github.com/BSVanon/Anvil/internal/txrelay"
	anvilwallet "github.com/BSVanon/Anvil/internal/wallet"
	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
	sdk "github.com/bsv-blockchain/go-sdk/wallet"
	"github.com/stretchr/testify/require"
)

type logLeakMoneyCall struct {
	server        *Server
	body          string
	wantJSON      string
	refusal       logLeakResponseContract
	refusalVisits int
	verify        func(*testing.T, *httptest.ResponseRecorder) map[string]string
	visits        func() int
	sanctioned    func() logLeakSanctionedRecord
}

type logLeakMoneyFixture func(*testing.T, *testlog.Sentinels, bool) logLeakMoneyCall

type logLeakMoneyVariant struct {
	name          string
	fixture       logLeakMoneyFixture
	successFields []string
}

func logLeakMoneyProbe(path string, fixture logLeakMoneyFixture, extraSuccesses ...logLeakMoneyVariant) logLeakCountedProbe {
	return func(t *testing.T, checks *logLeakProbeChecks) {
		variants := []logLeakMoneyVariant{
			{"success", fixture, checks.row.successFields},
			{"refusal", fixture, nil},
		}
		for _, variant := range append(variants, extraSuccesses...) {
			refused := variant.name == "refusal"
			checks.runStep(t, variant.name, refused, func(t *testing.T) {
				id := "GT-7/POST " + path + "/" + variant.name
				s := testlog.For(id)
				capture := testlog.Start(t)
				call := variant.fixture(t, &s, refused)
				req := logLeakMoneyRequest(t, path, s, call, refused)
				request := auditLogLeakRequest(t, req, &s)
				w := httptest.NewRecorder()
				call.server.Handler().ServeHTTP(w, req)
				visits := call.visits()

				// Capture findings even if the exact contract assertion also fails.
				find := func(out testlog.Output, values map[string]string) []testlog.Finding {
					found := append(s.InOutput(out), s.InHeaders(w.Result().Header)...)
					return append(found, logLeakBodyWithValues(s, w.Body.Bytes(), values)...)
				}
				if refused {
					checkLogLeak(t, id, find(capture.Finish(), nil))
					call.refusal.check(t, w.Code, w.Result().Header, w.Body.String(), s)
					require.Equal(t, call.refusalVisits, visits, "helper visits on refusal")
					return
				}
				if w.Code != http.StatusOK {
					checkLogLeak(t, id, find(capture.Finish(), nil))
				}
				require.Equal(t, http.StatusOK, w.Code, w.Body.String())
				values := call.verify(t, w)
				require.ElementsMatch(t, variant.successFields, slices.Collect(maps.Keys(values)))
				var record logLeakSanctionedRecord
				if call.sanctioned != nil {
					record = call.sanctioned()
					require.NoError(t, record.checkRequest(req, request))
					require.Equal(t, values["txid"], record.value)
				}
				out := capture.Finish()
				checkLogLeak(t, id, append(find(out, values), record.find(out, w.Result().Header, w.Body.Bytes(), values)...))
				if call.wantJSON != "" {
					requireLogLeakRecorderJSON(t, w, call.wantJSON)
				}
				checks.success(t, w.Result().Header, visits)
			})
		}
	}
}

func logLeakMoneyRequest(t *testing.T, path string, s testlog.Sentinels, call logLeakMoneyCall, refused bool) *http.Request {
	t.Helper()
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, path+"?probe="+s.Query, strings.NewReader(call.body))
	setLogLeakHeaders(req, s)
	token := s.Form
	if refused && call.refusal.status == http.StatusUnauthorized {
		token = s.Path
	}
	req.Header.Set("X-Anvil-Auth", token)
	return req
}

func logLeakWalletRefusal() logLeakResponseContract {
	return logLeakJSONContract(http.StatusUnauthorized, logLeakErrorJSON("unauthorized")).withHeaders(noRefusalHeaders.header(false))
}

func logLeakSDKJSON(s *testlog.Sentinels, kind string, b []byte) {
	s.RegisterByteArray(kind+" byte array", b)
	registerLogLeakBinaryRequest(s, b)
}

func logLeakMarshal(t *testing.T, value any) string {
	t.Helper()
	raw, err := json.Marshal(value)
	require.NoError(t, err)
	return string(raw)
}

func logLeakNodeWallet(t *testing.T, token, dir string) (*Server, *anvilwallet.NodeWallet, *headers.Store) {
	t.Helper()
	key, identity, _ := newKeyWallet(t)
	arc := txrelay.NewARCClient("https://wallet-provider.example", "")
	srv := testServerWithConfig(t, func(cfg *ServerConfig) {
		cfg.AuthToken = token
		cfg.IdentityPub = identity
		cfg.Broadcaster = txrelay.NewBroadcaster(txrelay.NewMempool(), arc, slog.Default())
	})
	t.Cleanup(srv.Close)
	nw, err := anvilwallet.New(key.Wif(), dir, srv.headerStore.(*headers.Store), nil, srv.broadcaster, arc, slog.Default())
	require.NoError(t, err)
	t.Cleanup(nw.Close)
	nw.RegisterRoutes(srv.Mux(), srv.RequireAuth)
	return srv, nw, srv.headerStore.(*headers.Store)
}

type logLeakWalletBroadcast struct {
	tx    atomic.Pointer[transaction.Transaction]
	calls atomic.Int32
}

func logLeakWalletARC(t *testing.T, fail string) *logLeakWalletBroadcast {
	t.Helper()
	arc := &logLeakWalletBroadcast{}
	netguard.SetRoundTripperForTest(t, paymentRoundTripFunc(func(r *http.Request) (*http.Response, error) {
		require.Equal(t, "wallet-provider.example", r.URL.Host)
		require.Equal(t, http.MethodPost, r.Method)
		raw, err := io.ReadAll(r.Body)
		require.NoError(t, err)
		tx, err := transaction.NewTransactionFromBytes(raw)
		require.NoError(t, err)
		arc.tx.Store(tx)
		arc.calls.Add(1)
		if fail != "" {
			return nil, errors.New(fail)
		}
		response := txrelay.ARCResponse{Status: "SEEN_ON_NETWORK", TxID: tx.TxID().String()}
		return pullResponse(http.StatusOK, []byte(logLeakMarshal(t, response)), -1), nil
	}))
	return arc
}

const (
	logLeakWalletFunding = 108739
	logLeakWalletVout    = 7
)

func logLeakWalletPayment(t *testing.T, s *testlog.Sentinels, hs *headers.Store, nw *anvilwallet.NodeWallet) (sdk.InternalizeActionArgs, string) {
	t.Helper()
	args, txid := adminDepositPaymentAt(t, hs, nw.Wallet(), []byte(s.Path), []byte(s.Query), logLeakWalletVout, logLeakWalletFunding)
	args.Description = s.Body
	args.Labels = []string{s.Form}
	payment := args.Outputs[0].PaymentRemittance
	s.RegisterExact("derivation prefix", base64.StdEncoding.EncodeToString(payment.DerivationPrefix))
	s.RegisterExact("derivation suffix", base64.StdEncoding.EncodeToString(payment.DerivationSuffix))
	s.RegisterExact("sender identity", payment.SenderIdentityKey.ToDERHex())
	s.RegisterExact("payment output index", strconv.Itoa(logLeakWalletVout))
	s.RegisterExact("payment txid", txid)
	s.RegisterExact("payment value", strconv.Itoa(logLeakWalletFunding))
	logLeakSDKJSON(s, "payment BEEF", args.Tx)
	return args, txid
}

func logLeakWalletBalance(t *testing.T, nw *anvilwallet.NodeWallet) uint64 {
	t.Helper()
	sats, err := anvilwallet.BasketSatoshis(t.Context(), nw.Wallet(), "default", "anvil")
	require.NoError(t, err)
	return sats
}

func logLeakWalletInternalize(t *testing.T, s *testlog.Sentinels, _ bool) logLeakMoneyCall {
	srv, nw, hs := logLeakNodeWallet(t, s.Form, t.TempDir())
	args, txid := logLeakWalletPayment(t, s, hs, nw)
	arc := logLeakWalletARC(t, "")
	require.Zero(t, logLeakWalletBalance(t, nw))
	return logLeakMoneyCall{
		server: srv, body: logLeakMarshal(t, args), refusal: logLeakWalletRefusal(),
		visits: func() int { return int(arc.calls.Load()) },
		verify: func(t *testing.T, w *httptest.ResponseRecorder) map[string]string {
			require.EqualValues(t, 1, arc.calls.Load())
			require.Equal(t, txid, arc.tx.Load().TxID().String())
			requireLogLeakRecorderJSON(t, w, `{"accepted":true}`)
			require.EqualValues(t, logLeakWalletFunding, logLeakWalletBalance(t, nw))
			return nil
		},
	}
}

func logLeakWalletInvoice(t *testing.T, s *testlog.Sentinels, _ bool) logLeakMoneyCall {
	dir := t.TempDir()
	const previousID, invoiceID = "582961347", "582961348"
	db, err := store.OpenWithRecover(filepath.Join(dir, "invoices"), nil)
	require.NoError(t, err)
	seedErr := db.Put([]byte(previousID), []byte(logLeakMarshal(t, anvilwallet.Invoice{ID: previousID})), nil)
	require.NoError(t, db.Close())
	require.NoError(t, seedErr)
	srv, nw, _ := logLeakNodeWallet(t, s.Form, dir)
	key, payer, _ := newKeyWallet(t)
	s.RegisterExact("invoice counterparty", payer)
	s.RegisterExact("invoice id", invoiceID)
	own := true
	pub, err := nw.Wallet().GetPublicKey(t.Context(), sdk.GetPublicKeyArgs{ForSelf: &own, EncryptionArgs: sdk.EncryptionArgs{
		ProtocolID: sdk.Protocol{SecurityLevel: sdk.SecurityLevelEveryApp, Protocol: "invoice payment"},
		KeyID:      invoiceID, Counterparty: sdk.Counterparty{Type: sdk.CounterpartyTypeOther, Counterparty: key.PubKey()},
	}}, "anvil")
	require.NoError(t, err)
	pubkey := pub.PublicKey.ToDERHex()
	addr, err := script.NewAddressFromPublicKey(pub.PublicKey, chainnet.Active().MainnetAddresses())
	require.NoError(t, err)
	address := addr.AddressString
	s.RegisterExact("invoice address", address)
	s.RegisterExact("invoice public key", pubkey)
	return logLeakMoneyCall{
		server: srv, body: fmt.Sprintf(`{"counterparty":%q,"description":%q}`, payer, s.Body), refusal: logLeakWalletRefusal(),
		visits: func() int {
			nw.Close()
			db, err := store.OpenWithRecover(filepath.Join(dir, "invoices"), nil)
			require.NoError(t, err)
			defer db.Close()
			present, err := db.Has([]byte(invoiceID), nil)
			require.NoError(t, err)
			if !present {
				return 0
			}
			raw, err := db.Get([]byte(invoiceID), nil)
			require.NoError(t, err)
			var saved anvilwallet.Invoice
			require.NoError(t, json.Unmarshal(raw, &saved))
			require.Equal(t, invoiceID, saved.ID)
			require.Equal(t, payer, saved.Counterparty)
			require.Equal(t, address, saved.Address)
			require.Equal(t, pubkey, saved.PublicKey)
			require.Equal(t, s.Body, saved.Description)
			return 1
		},
		verify: func(t *testing.T, w *httptest.ResponseRecorder) map[string]string {
			requireLogLeakRecorderJSON(t, w, fmt.Sprintf(`{"id":%q,"address":%q,"public_key":%q,"description":%q}`, invoiceID, address, pubkey, s.Body))
			return map[string]string{"id": invoiceID, "address": address, "public_key": pubkey, "description": s.Body}
		},
	}
}

func TestLogLeakMoneyWireArrayAudit(t *testing.T) {
	s := testlog.For(t.Name())
	blob := []byte(s.Body)
	logLeakSDKJSON(&s, "wallet fixture", blob)
	wire := logLeakMarshal(t, sdk.BytesList(blob))
	request := func(body string) *http.Request {
		r := httptest.NewRequestWithContext(t.Context(), http.MethodPost, adminWalletDepositPath, strings.NewReader(body))
		setLogLeakHeaders(r, s)
		return r
	}
	require.NoError(t, validateLogLeakRequest(request(`{"tx":`+wire+`}`), s))
	require.ErrorContains(t, validateLogLeakRequest(request(`{"tx":`+wire+`,"tx":[245]}`), s), "untracked body tx.*")
	require.Contains(t, s.Find("log", "tx="+wire), testlog.Finding{Surface: "log", Kind: "wallet fixture byte array"})
	require.Contains(t, s.Find("log", "tx="+base64.StdEncoding.EncodeToString(blob)), testlog.Finding{Surface: "log", Kind: "binary request body"})
}

func TestLogLeakRegisteredArrayKeepsLeafAudit(t *testing.T) {
	for _, array := range []string{`["alpha",{"name":"beta"}]`, `[65,66]`, `[256]`, `[-1]`, `[65.5]`, `[null]`, `[[65]]`} {
		t.Run(array, func(t *testing.T) {
			s := testlog.For(t.Name())
			s.RegisterExact("fixture", array)
			req := httptest.NewRequest(http.MethodPost, "/wallet/internalize", strings.NewReader(`{"tx":`+array+`}`))
			require.ErrorContains(t, validateLogLeakRequest(req, s), "untracked body tx.")
		})
	}
	s := testlog.For(t.Name())
	const array = `["alpha",{"name":"beta"}]`
	s.RegisterExact("fixture", array)
	req := httptest.NewRequest(http.MethodPost, "/wallet/internalize", strings.NewReader(`{"tx":`+array+`}`))
	err := validateLogLeakRequest(req, s)
	require.ErrorContains(t, err, `untracked body tx.* = "alpha"`)
	require.ErrorContains(t, err, `untracked body tx.*.name = "beta"`)
	s.RegisterExact("first leaf", "alpha")
	s.RegisterExact("second leaf", "beta")
	require.NoError(t, validateLogLeakRequest(req, s))
}

func TestLogLeakMoneyGoByteArray(t *testing.T) {
	s := testlog.For(t.Name())
	logLeakSDKJSON(&s, "wallet fixture", []byte{65, 66})
	require.Contains(t, s.Find("log", "tx=[65 66]"), testlog.Finding{Surface: "log", Kind: "wallet fixture byte array"})
}
