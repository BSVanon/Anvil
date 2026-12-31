package api

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/BSVanon/Anvil/internal/beefnorm"
	"github.com/BSVanon/Anvil/internal/doctor"
	"github.com/BSVanon/Anvil/internal/testlog"
	"github.com/bsv-blockchain/go-sdk/transaction"
	ohttp "github.com/chris-wood/ohttp-go"
	"github.com/stretchr/testify/require"
)

func logLeakParserPanics(t *testing.T) {
	for _, site := range []string{"BEEF parse", "BEEF cache", "BRC-121", "tip credential", "BRC-31", "OHTTP decode"} {
		t.Run(site, func(t *testing.T) {
			s := testlog.For("GT-4/" + site)
			capture := testlog.Start(t)
			logLeakRealDecoder(t, site, s)
			calls := 0
			trigger := func() {
				calls++
				panic(s.Panic)
			}
			txParser := func([]byte) (*transaction.Transaction, error) {
				trigger()
				return nil, nil
			}
			beefParser := func([]byte) (*beefnorm.BEEF, error) {
				trigger()
				return nil, nil
			}
			var err error
			switch site {
			case "BEEF parse":
				var tx *transaction.Transaction
				tx, err = safeParseBEEFWith(nil, txParser)
				require.Nil(t, tx)
			case "BEEF cache":
				var stored bool
				stored, err = (&Server{}).cacheBEEFWithParser(nil, txParser)
				require.False(t, stored)
			case "BRC-121":
				var beef *beefnorm.BEEF
				beef, err = parseBRC121BEEFWith(nil, beefParser)
				require.Nil(t, beef)
			case "tip credential":
				var beef *beefnorm.BEEF
				beef, err = parseBEEFSafelyWith(nil, beefParser)
				require.Nil(t, beef)
			case "BRC-31":
				_, err = decodeBRC31HandshakeWith(func(any) error { trigger(); return nil })
			case "OHTTP decode":
				var request *http.Request
				request, err = decodeOHTTPInnerRequestWith(nil, func([]byte) (*http.Request, error) { trigger(); return nil, nil })
				require.Nil(t, request)
				require.EqualError(t, err, "invalid Binary HTTP request decoder panic")
			}
			require.Equal(t, 1, calls)
			// Internal errors can carry the value. Scan the process surfaces
			// here and exercise HTTP error bodies separately at their routes.
			require.Error(t, err)
			checkLogLeak(t, "GT-4/"+site, s.InOutput(capture.Finish()))
		})
	}
}

// Use production decoder entry points alongside the injected panic. Null
// reaches the SDK's real BRC-31 panic; the other cases prove real payload
// decoding and truncated-input refusal before testing recovery separately.
func logLeakRealDecoder(t *testing.T, site string, s testlog.Sentinels) {
	t.Helper()
	switch site {
	case "BRC-31":
		_, err := decodeBRC31Handshake([]byte("null"))
		require.ErrorContains(t, err, "decode handshake message:")
	case "OHTTP decode":
		req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "https://node.invalid/"+s.Path, nil)
		req.Pattern = "/{value}"
		auditLogLeakRequest(t, req, &s)
		wire := ohttp.BinaryRequest(*req)
		raw, err := wire.Marshal()
		require.NoError(t, err)
		decoded, err := decodeOHTTPInnerRequest(raw)
		require.NoError(t, err)
		require.Equal(t, "/"+s.Path, decoded.URL.Path)
		_, err = decodeOHTTPInnerRequest(raw[:1])
		require.Error(t, err)
	default:
		srv := testServer(t)
		defer srv.Close()
		id, payload, _ := makeRefreshBEEFs(t, srv, false)
		truncated := payload[:4]
		switch site {
		case "BEEF parse":
			tx, err := safeParseBEEF(payload)
			require.NoError(t, err)
			require.Equal(t, id, tx.TxID().String())
			_, err = safeParseBEEF(truncated)
			require.Error(t, err)
		case "BEEF cache":
			stored, err := srv.cacheBEEF(payload)
			require.NoError(t, err)
			require.True(t, stored)
			cached, err := srv.proofStore.GetBEEF(id)
			require.NoError(t, err)
			require.Equal(t, payload, cached)
			stored, err = srv.cacheBEEF(truncated)
			require.Error(t, err)
			require.False(t, stored)
		case "BRC-121", "tip credential":
			parse := parseBRC121BEEF
			if site == "tip credential" {
				parse = parseBEEFSafely
			}
			beef, err := parse(payload)
			require.NoError(t, err)
			require.Equal(t, id, beef.Subject.String())
			_, err = parse(truncated)
			require.Error(t, err)
		}
	}
}

func logLeakDoctorCORSPanic(t *testing.T) {
	s := testlog.For("GT-4/doctor cors")
	capture := testlog.Start(t)
	calls := 0
	mux := http.NewServeMux()
	mux.HandleFunc("HEAD /status", func(w http.ResponseWriter, _ *http.Request) {
		calls++
		w.Header().Set("Access-Control-Allow-Origin", "*")
		panic(s.Panic)
	})
	result := (&Server{mux: mux}).adminDoctorCORSResult(t.Context())
	require.Equal(t, 1, calls)
	require.Equal(t, doctor.Result{ID: "api.cors", Status: doctor.StatusWarn}, result)
	raw, err := json.Marshal(result)
	require.NoError(t, err)
	checkLogLeak(t, "GT-4/doctor cors", append(s.InOutput(capture.Finish()), s.Find("doctor result", string(raw))...))
}

func logLeakSiteDNSPanic(t *testing.T) {
	s := testlog.For("GT-4/site dns")
	capture := testlog.Start(t)
	calls := 0
	server := newSiteDNSTestServer(t, stubSiteDNS{ip: func(_ context.Context, host string) ([]net.IPAddr, error) {
		calls++
		if host != "dns.example." {
			t.Errorf("unexpected DNS query %q", host)
		}
		panic(s.Panic)
	}})
	defer server.Close()
	w := tokenAdminRequest(server, http.MethodGet, "/admin/sites/dns.example/dns?fresh=1", "operator", "")
	require.Equal(t, http.StatusOK, w.Code)
	require.Equal(t, 1, calls)
	testlog.RequireResponseJSON(t, w.Code, w.Result().Header, w.Body.Bytes())
	var report siteDNSReport
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &report))
	require.Equal(t, "dns.example", report.Domain)
	require.Equal(t, "other", report.Error)
	found := append(s.InHeaders(w.Result().Header), s.Find("body", w.Body.String())...)
	checkLogLeak(t, "GT-4/site dns", append(found, s.InOutput(capture.Finish())...))
}
