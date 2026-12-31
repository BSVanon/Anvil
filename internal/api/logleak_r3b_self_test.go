package api

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"github.com/BSVanon/Anvil/internal/channels"
	"github.com/BSVanon/Anvil/internal/testlog"
	"github.com/bsv-blockchain/go-sdk/auth/brc104"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/stretchr/testify/require"
)

func TestLogLeakR3bProbeMutations(t *testing.T) {
	for _, test := range []struct {
		name, row, target, reason string
	}{
		{"extra nonce header", "POST /.well-known/auth", logLeakAuthPath, "header X-Probe-Echo exposes handshake client nonce"},
		{"server nonce log", "POST /.well-known/auth", logLeakAuthPath, "log exposes handshake session nonce"},
		{"quote body log", "POST /upload", "/quote", "log exposes file size"},
		{"setup nonce log", "POST /.well-known/bsv-channel/v1/open", logLeakAuthPath, "log exposes handshake client nonce"},
		{"storage setup nonce log", "POST /upload", logLeakAuthPath, "log exposes handshake client nonce"},
		{"renew expiry log", "POST /renew", "/renew", "log exposes renewed expiry"},
		{"renew txid log", "POST /renew", "/renew", "log exposes advert txid"},
		{"renew outpoint log", "POST /renew", "/renew", "log exposes advert outpoint"},
		{"put txid log", "PUT /put", "/put", "log exposes advert txid"},
		{"put outpoint log", "PUT /put", "/put", "log exposes advert outpoint"},
		{"payee script log", "POST /upload", "/upload", "log exposes direct payment locking script"},
		{"channel setup body", "POST /.well-known/bsv-channel/v1/close", channelPaidPath, "Should be empty"},
	} {
		t.Run(test.name, func(t *testing.T) {
			expectLogLeakProbeFailure(t, test.reason, func() {
				row := logLeakRoutes[test.row]
				require.NotNil(t, row.probe, "missing counted probe for %s", test.row)
				checks := &logLeakProbeChecks{pattern: test.row, row: row}
				checks.wrapHandler = func(srv *Server, next http.Handler) http.Handler {
					return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						if r.URL.Path != test.target {
							next.ServeHTTP(w, r)
							return
						}
						if strings.HasSuffix(test.name, "setup nonce log") || test.name == "quote body log" {
							logProbeSetupRequest(t, r)
						}
						rec := httptest.NewRecorder()
						next.ServeHTTP(rec, r)
						mutateLogLeakProbeResponse(t, srv, r, rec, test.name)
						maps.Copy(w.Header(), rec.Header())
						w.WriteHeader(rec.Code)
						_, err := w.Write(rec.Body.Bytes())
						require.NoError(t, err)
					})
				}
				row.probe(t, checks)
			})
		})
	}
}

func logProbeSetupRequest(t *testing.T, r *http.Request) {
	t.Helper()
	body, err := io.ReadAll(r.Body)
	require.NoError(t, err)
	r.Body = io.NopCloser(bytes.NewReader(body))
	if r.URL.Path == "/quote" {
		log.Print(string(body))
		return
	}
	var fields struct {
		InitialNonce string `json:"initialNonce"`
	}
	require.NoError(t, json.Unmarshal(body, &fields))
	require.NotEmpty(t, fields.InitialNonce)
	log.Print(fields.InitialNonce)
}

func mutateLogLeakProbeResponse(t *testing.T, srv *Server, r *http.Request, rec *httptest.ResponseRecorder, mutation string) {
	t.Helper()
	switch mutation {
	case "extra nonce header", "server nonce log":
		if rec.Code != http.StatusOK {
			return
		}
		if mutation == "extra nonce header" {
			rec.Header().Set("X-Probe-Echo", rec.Header().Get(brc104.HeaderYourNonce))
		} else {
			log.Print(rec.Header().Get(brc104.HeaderNonce))
		}
	case "payee script log":
		if rec.Code != http.StatusPaymentRequired {
			return
		}
		var offer directPaymentOffer
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &offer))
		log.Print(offer.PayeeLockingScriptHex)
	case "channel setup body":
		rec.Body.WriteString("unexpected payment setup body")
	case "renew expiry log", "renew txid log", "renew outpoint log", "put txid log", "put outpoint log":
		if rec.Code != http.StatusOK {
			return
		}
		objects, truncated, err := srv.storageStore().List("", true, 3)
		require.NoError(t, err)
		require.False(t, truncated)
		var renewed struct {
			NewExpiryTime int64 `json:"newExpiryTime"`
		}
		if r.URL.Path == "/renew" {
			require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &renewed))
		}
		for _, obj := range objects {
			if obj.AdvertOutpoint == "" ||
				(r.URL.Path == "/renew" && obj.Expiry != renewed.NewExpiryTime) ||
				(r.URL.Path == "/put" && obj.ID != r.URL.Query().Get("objectID")) {
				continue
			}
			switch mutation {
			case "renew expiry log":
				log.Print(strconv.FormatInt(obj.Expiry, 10))
			case "renew txid log", "put txid log":
				outpoint, err := transaction.OutpointFromString(obj.AdvertOutpoint)
				require.NoError(t, err)
				log.Print(outpoint.Txid.String())
			default:
				log.Print(obj.AdvertOutpoint)
			}
			return
		}
		t.Fatal("missing active advert for mutation on " + r.URL.Path)
	}
}

func TestLogLeakR3bSeededRefundSignatures(t *testing.T) {
	for _, state := range []string{channels.StateOpened, channels.StateAwaitingConfirmation, channels.StateActive} {
		t.Run(state, func(t *testing.T) {
			expectLogLeakProbeFailure(t, "log exposes seeded refund signature", func() {
				c := &logLeakBoxCall{t: t, id: t.Name(), s: testlog.For(t.Name()), capture: testlog.Start(t)}
				_, nodeID, node := newKeyWallet(t)
				f := newChannelLifecycleFixture(t, node, nodeID, c.s.TxID, 67, state)
				trackLogLeakChannel(c, f)
				record, ok := f.store.Get(f.channelID)
				require.True(t, ok)
				log.Print(record.RefundSignature)
				c.checkPrivacy(queueAnswer{}, nil)
			})
		})
	}
}

func TestLogLeakR3bUploadURLFragment(t *testing.T) {
	expectLogLeakProbeFailure(t, "upload URL fragment", func() {
		c := &logLeakBoxCall{t: t}
		parseLogLeakUploadURL(c, "https://node.invalid/put?grant=example#unexpected")
	})
}

func expectLogLeakProbeFailure(t *testing.T, reason string, mutatedProbe func()) {
	t.Helper()
	const env = "ANVIL_TEST_R3B_MUTATION"
	if os.Getenv(env) == t.Name() {
		mutatedProbe()
		return
	}
	parts := strings.Split(t.Name(), "/")
	for i, name := range parts {
		parts[i] = "^" + regexp.QuoteMeta(name) + "$"
	}
	cmd := exec.Command(os.Args[0], "-test.run="+strings.Join(parts, "/"))
	cmd.Env = append(os.Environ(), fmt.Sprintf("%s=%s", env, t.Name()))
	out, err := cmd.CombinedOutput()
	require.Error(t, err, "mutated probe passed: %s", out)
	require.Contains(t, string(out), reason)
}
