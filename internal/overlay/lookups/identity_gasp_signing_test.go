package lookups_test

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/BSVanon/Anvil/internal/api"
	"github.com/BSVanon/Anvil/internal/overlay/lookups"
	"github.com/BSVanon/Anvil/internal/overlay/v3engine"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/gasp"
	authhttp "github.com/bsv-blockchain/go-sdk/auth/clients/authhttp"
	"github.com/bsv-blockchain/go-sdk/chainhash"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/bsv-blockchain/go-sdk/wallet"
	"github.com/stretchr/testify/require"
)

const (
	memberGASPListPath = "/member/requestSyncResponse"
	memberGASPNodePath = "/member/requestForeignGASPNode"
)

type identityGASPWriter struct{ http.ResponseWriter }

func (w identityGASPWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func TestIdentityGASPSignedBufferThroughServer(t *testing.T) {
	for _, path := range []string{memberGASPListPath, memberGASPNodePath} {
		t.Run(path, func(t *testing.T) {
			f := lookups.NewIdentityServeFixture(t)
			require.NoError(t, f.Service.RunIdentityEvidencePass(t.Context()))
			tx, _, _ := lookups.IdentityServeCertificate(t, 51)
			op := f.Admit(t, tx, false)
			h := v3engine.NewHandlers(gaspEngine(t, f, true))
			afterHandler := func(handler http.HandlerFunc) http.HandlerFunc {
				return func(w http.ResponseWriter, r *http.Request) {
					handler(identityGASPWriter{w}, r)
					if err := f.Store.MarkUTXOsAsSpent(r.Context(), []*transaction.Outpoint{op}, gaspIdentity, &chainhash.Hash{1}); err != nil {
						t.Errorf("spend after handler: %v", err)
					}
				}
			}
			fetch := signedGASPFetch(t, afterHandler(h.MemberRequestSyncResponse), afterHandler(h.MemberRequestForeignGASPNode))
			if path == memberGASPNodePath {
				status, body := fetch(path, gasp.NodeRequest{GraphID: op, Txid: &op.Txid, OutputIndex: op.Index})
				require.Equal(t, http.StatusNotFound, status, string(body))
				require.NotContains(t, string(body), "rawTx")
				return
			}
			status, body := fetch(path, gasp.InitialRequest{Limit: 1})
			require.Equal(t, http.StatusOK, status, string(body))
			var page identityGASPPage
			require.NoError(t, json.Unmarshal(body, &page))
			require.NotNil(t, page.UTXOList)
			require.Empty(t, page.UTXOList)
			require.NotNil(t, page.Resume)
			require.Equal(t, op, page.Resume.After)
		})
	}
}

func TestIdentityGASPSigningDropsRenderOnError(t *testing.T) {
	for _, path := range []string{memberGASPListPath, memberGASPNodePath} {
		t.Run(path, func(t *testing.T) {
			handler := func(w http.ResponseWriter, _ *http.Request) {
				// Exercise the signing writer with a handler that registers
				// rendering and then declines to send a successful response.
				inner := w
				for {
					if buffered, ok := inner.(interface{ BeforeSigning(func()) }); ok {
						buffered.BeforeSigning(func() { _, _ = io.WriteString(w, "rendered") })
						break
					}
					wrapped, ok := inner.(interface{ Unwrap() http.ResponseWriter })
					if !ok {
						t.Error("signing writer is missing")
						return
					}
					inner = wrapped.Unwrap()
				}
				w.WriteHeader(http.StatusUnprocessableEntity)
				_, _ = io.WriteString(w, "rejected")
			}
			status, body := signedGASPFetch(t, handler, handler)(path, gasp.InitialRequest{})
			require.Equal(t, http.StatusUnprocessableEntity, status, string(body))
			require.Equal(t, "rejected", string(body))
		})
	}
}

func signedGASPFetch(t *testing.T, list, node http.HandlerFunc) func(string, any) (int, []byte) {
	t.Helper()
	newWallet := func() (string, wallet.Interface) {
		key, err := ec.NewPrivateKey()
		require.NoError(t, err)
		w, err := wallet.NewCompletedProtoWallet(key)
		require.NoError(t, err)
		return key.PubKey().ToDERHex(), w
	}
	nodeID, nodeWallet := newWallet()
	memberID, memberWallet := newWallet()
	apiServer := api.NewServer(api.ServerConfig{IdentityPub: nodeID, Wallet: nodeWallet, MemberGASP: api.MemberGASPConfig{
		SyncResponse: list, ForeignNode: node, AllowedPeers: []string{memberID},
	}})
	t.Cleanup(apiServer.Close)
	server := httptest.NewServer(apiServer.Handler())
	t.Cleanup(server.Close)
	client := authhttp.New(memberWallet, authhttp.WithoutLogging(), authhttp.WithHttpClient(server.Client()))
	return func(path string, payload any) (int, []byte) {
		t.Helper()
		data, err := json.Marshal(payload)
		require.NoError(t, err)
		response, err := client.Fetch(t.Context(), server.URL+path, &authhttp.SimplifiedFetchRequestOptions{
			Method: http.MethodPost, Body: data,
			Headers: map[string]string{"Content-Type": "application/json", "X-BSV-Topic": gaspIdentity},
		})
		require.NoError(t, err, path)
		defer response.Body.Close()
		body, err := io.ReadAll(response.Body)
		require.NoError(t, err)
		return response.StatusCode, body
	}
}
