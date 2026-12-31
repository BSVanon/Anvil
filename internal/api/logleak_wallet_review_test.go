package api

import (
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/BSVanon/Anvil/internal/testlog"
	sdk "github.com/bsv-blockchain/go-sdk/wallet"
	"github.com/stretchr/testify/require"
)

func TestLogLeakGeneratedWalletBinaries(t *testing.T) {
	for _, path := range []string{"/wallet/create-action", "/wallet/send", "/wallet/sign-action"} {
		t.Run(strings.TrimPrefix(path, "/wallet/"), func(t *testing.T) {
			s := testlog.For(t.Name())
			call := logLeakWalletSpend(path)(t, &s, false)
			req := logLeakMoneyRequest(t, path, s, call, false)
			auditLogLeakRequest(t, req, &s)
			w := httptest.NewRecorder()
			call.server.Handler().ServeHTTP(w, req)
			require.Equal(t, http.StatusOK, w.Code, w.Body.String())
			values := call.verify(t, w)

			// These are isolated Debug records. A match must come from the
			// bytes of the generated value tracked by the real route fixture.
			checkHex := func(t *testing.T, value string) {
				t.Helper()
				require.NotEmpty(t, value)
				var log strings.Builder
				logger := slog.New(slog.NewTextHandler(&log, &slog.HandlerOptions{Level: slog.LevelDebug}))
				logger.Debug("generated wallet value", "value", value)
				require.Contains(t, s.InOutput(testlog.Output{Log: log.String()}),
					testlog.Finding{Surface: "log", Kind: "binary request body"})
			}
			t.Run("BEEF", func(t *testing.T) {
				if path == "/wallet/send" {
					// The pre-existing wire registration already covers lowercase hex.
					raw, err := hex.DecodeString(values["beef"])
					require.NoError(t, err)
					checkHex(t, strings.ToUpper(hex.EncodeToString(raw)))
					return
				}
				raw, err := base64.StdEncoding.DecodeString(values["tx"])
				require.NoError(t, err)
				checkHex(t, hex.EncodeToString(raw))
			})
			if path == "/wallet/sign-action" {
				t.Run("reference", func(t *testing.T) {
					var args sdk.SignActionArgs
					require.NoError(t, json.Unmarshal([]byte(call.body), &args))
					checkHex(t, hex.EncodeToString(args.Reference))
				})
			}
		})
	}
}

func TestLogLeakWalletSanctionedRecord(t *testing.T) {
	for _, path := range []string{"/wallet/create-action", "/wallet/send", "/wallet/sign-action"} {
		t.Run(path, func(t *testing.T) {
			s := testlog.For(t.Name())
			capture := testlog.Start(t)
			call := logLeakWalletSpend(path)(t, &s, false)
			req := logLeakMoneyRequest(t, path, s, call, false)
			request := auditLogLeakRequest(t, req, &s)
			w := httptest.NewRecorder()
			call.server.Handler().ServeHTTP(w, req)
			require.Equal(t, http.StatusOK, w.Code, w.Body.String())
			values := call.verify(t, w)
			record := call.sanctioned()
			require.NoError(t, record.checkRequest(req, request))
			out := capture.Finish()
			require.NotEmpty(t, (testlog.Sentinels{TxID: record.value}).InOutput(out), "node's INFO record ran")
			headers, body := w.Result().Header, w.Body.Bytes()
			require.Empty(t, record.find(out, headers, body, values))

			for _, mutant := range []struct {
				name, surface string
				plant         func(*testlog.Output, http.Header) []byte
			}{
				{"second record", "log", func(o *testlog.Output, _ http.Header) []byte {
					o.Log += out.Log
					return body
				}},
				{"another attribute", "log", func(o *testlog.Output, _ http.Header) []byte {
					var log strings.Builder
					slog.New(slog.NewTextHandler(&log, nil)).Info(record.message, record.key, record.value, "other", record.value)
					o.Log = log.String()
					return body
				}},
				{"wrong level", "log", func(o *testlog.Output, _ http.Header) []byte {
					o.Log = strings.ReplaceAll(o.Log, `level=INFO msg="wallet transaction admitted to mempool"`, `level=WARN msg="wallet transaction admitted to mempool"`)
					return body
				}},
				{"wrong message", "log", func(o *testlog.Output, _ http.Header) []byte {
					o.Log = strings.ReplaceAll(o.Log, record.message, record.message+" again")
					return body
				}},
				{"wrong key", "log", func(o *testlog.Output, _ http.Header) []byte {
					o.Log = strings.ReplaceAll(o.Log, " txid="+record.value, " other="+record.value)
					return body
				}},
				{"stderr", "stderr", func(o *testlog.Output, _ http.Header) []byte {
					o.Stderr += record.value
					return body
				}},
				{"stdout", "stdout", func(o *testlog.Output, _ http.Header) []byte {
					o.Stdout += record.value
					return body
				}},
				{"header", "header X-Fault", func(_ *testlog.Output, h http.Header) []byte {
					h.Set("X-Fault", record.value)
					return body
				}},
				{"body", "body", func(_ *testlog.Output, _ http.Header) []byte {
					return []byte(fmt.Sprintf(`{"txid":%q,"other":"prefix%ssuffix"}`, record.value, record.value))
				}},
			} {
				t.Run(mutant.name, func(t *testing.T) {
					o, h := out, headers.Clone()
					b := mutant.plant(&o, h)
					require.Equal(t, []testlog.Finding{{Surface: mutant.surface, Kind: "txid"}}, record.find(o, h, b, values))
				})
			}
		})
	}
}

func TestLogLeakSanctionRefusesRequestTransactions(t *testing.T) {
	s := testlog.For(t.Name())
	_, nw, hs := logLeakNodeWallet(t, s.Form, t.TempDir())
	payment, id := logLeakWalletPayment(t, &s, hs, nw)
	record := logLeakSanctionedRecord{slog.LevelInfo, "wallet transaction admitted to mempool", "txid", id}
	for _, tc := range []struct{ name, path, body, header string }{
		{"internalize", "/wallet/internalize", logLeakMarshal(t, payment), ""},
		{"payment header", "/wallet/send", "", logLeakMarshal(t, brc105PaymentEnvelope{
			DerivationPrefix: s.Path, DerivationSuffix: s.Query, Transaction: payment.Tx,
		})},
		{"explicit id", "/wallet/send", fmt.Sprintf(`{"description":"prefix%ssuffix"}`, id), ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, tc.path, strings.NewReader(tc.body))
			if tc.header != "" {
				req.Header.Set(HeaderBSVPayment, tc.header)
			}
			values, err := logLeakRequestValues(req, s)
			require.NoError(t, err)
			require.Error(t, record.checkRequest(req, values))
		})
	}
}

func TestLogLeakGeneratedMoneyValues(t *testing.T) {
	for _, tc := range []struct {
		path, field, kind string
		fixture           logLeakMoneyFixture
	}{
		{"/admin/storage/upload", "hmac", "upload hmac", logLeakAdminStorageUpload},
		{"/admin/storage/upload", "uploader", "upload uploader", logLeakAdminStorageUpload},
		{"/wallet/invoice", "id", "invoice id", logLeakWalletInvoice},
	} {
		t.Run(tc.field, func(t *testing.T) {
			s := testlog.For(t.Name())
			capture := testlog.Start(t)
			call := tc.fixture(t, &s, false)
			req := logLeakMoneyRequest(t, tc.path, s, call, false)
			auditLogLeakRequest(t, req, &s)
			w := httptest.NewRecorder()
			call.server.Handler().ServeHTTP(w, req)
			require.Equal(t, http.StatusOK, w.Code, w.Body.String())
			require.Equal(t, 1, call.visits())
			call.verify(t, w)

			var answer map[string]json.RawMessage
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &answer))
			var value string
			if tc.field == "id" {
				require.NoError(t, json.Unmarshal(answer["id"], &value))
			} else {
				var uploadURL string
				require.NoError(t, json.Unmarshal(answer["uploadURL"], &uploadURL))
				parsed, err := url.Parse(uploadURL)
				require.NoError(t, err)
				value = parsed.Query().Get(tc.field)
			}
			require.NotEmpty(t, value)
			slog.Debug("generated value fixture", "value", value)
			require.Contains(t, s.InOutput(capture.Finish()), testlog.Finding{Surface: "log", Kind: tc.kind})
		})
	}
}
