package api

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/ohttpgateway"
	"github.com/BSVanon/Anvil/internal/sidecar"
	"github.com/BSVanon/Anvil/internal/testlog"
	authhttp "github.com/bsv-blockchain/go-sdk/auth/clients/authhttp"
	ohttp "github.com/chris-wood/ohttp-go"
	"github.com/stretchr/testify/require"
)

func logLeakSidecarPath(method string) logLeakCountedProbe {
	return func(t *testing.T, record func(int)) {
		for _, variant := range []string{"success", "helper error"} {
			t.Run(variant, func(t *testing.T) {
				logLeakSidecarCall(t, method, variant, method == http.MethodPost, record)
			})
		}
	}
}

func logLeakSidecarCall(t *testing.T, method, variant string, inner bool, record func(int)) {
	t.Helper()
	id := "GT-7/" + method + " /svc//" + variant
	s := testlog.For(id)
	capture := testlog.Start(t)
	stub := newSidecarStub(t, func(w http.ResponseWriter, _ sidecarCall) {
		w.Header().Set("X-Upstream-Private", s.Upstream)
		if variant == "helper error" {
			http.Error(w, s.Upstream, http.StatusPaymentRequired)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"served":true}`)
	})
	registry, _ := runSidecarRegistry(t, stub.server.URL, func(entry *sidecar.Entry) {
		entry.Auth = "brc31"
		entry.Methods = []string{method}
	})
	_, identity, wallet := newKeyWallet(t)
	srv := testServerWithConfig(t, func(cfg *ServerConfig) {
		cfg.Wallet, cfg.IdentityPub = wallet, identity
	})
	defer srv.Close()
	srv.SetSidecars(registry)
	if inner {
		installTestOHTTP(t, srv, ohttpgateway.Options{}, 0, 0)
	}
	outer := httptest.NewUnstartedServer(srv.Handler())
	outer.Config.ErrorLog = capture.ErrorLog()
	outer.Start()
	defer outer.Close()
	client := outer.Client()
	if inner {
		srv.publicURL = outer.URL
		client = &http.Client{
			Timeout: 5 * time.Second,
			Transport: ohttpTestTransport{
				gatewayURL: outer.URL,
				client:     ohttp.NewDefaultClient(ohttpPublicConfig(t, outer.URL)),
				outer:      outer.Client(),
			},
		}
	}
	_, _, caller := newKeyWallet(t)
	query := "value=" + s.Query
	path := "/" + s.Path
	var payload []byte
	if method != http.MethodGet {
		payload = []byte(fmt.Sprintf(`{"value":%q}`, s.Body))
	}
	headers := &logLeakSignedHeaders{path: "/svc/x" + path}
	wrappedClient := *client
	wrappedClient.Transport = headers.wrap(client.Transport)
	response, err := authhttp.New(caller, authhttp.WithHttpClient(&wrappedClient), authhttp.WithoutLogging()).Fetch(t.Context(),
		outer.URL+"/svc/x"+path+"?"+query, &authhttp.SimplifiedFetchRequestOptions{
			Method: method, Body: payload,
			Headers: map[string]string{"content-type": "application/json"},
		})
	require.NoError(t, err)
	body := logLeakResponse(t, response)
	recorded := stub.recorded()
	require.Len(t, recorded, 1, "real forward calls")
	require.Equal(t, method, recorded[0].method)
	require.Equal(t, path, recorded[0].path)
	require.Equal(t, query, recorded[0].query)
	require.Equal(t, string(payload), string(recorded[0].body))
	if variant == "helper error" {
		failure := sidecar.Unavailable(http.StatusBadGateway)
		require.Equal(t, failure.Status, response.StatusCode)
		requireLogLeakJSONEq(t, fmt.Sprintf(`{"status":"error","code":%q,"description":%q,"error":%q}`,
			failure.Code, failure.Description, failure.Description), body)
	} else {
		require.Equal(t, http.StatusOK, response.StatusCode)
		requireLogLeakJSONEq(t, `{"served":true}`, body)
	}
	outer.Close()
	found := append(headers.findings(t, s, response.Header, identity), s.Find("body", body)...)
	checkLogLeak(t, id, append(found, s.InOutput(capture.Finish())...))
	if variant == "success" {
		record(len(recorded))
	}
}

// AuthFetch exposes a synthetic response after signature verification.
// Capture the transport headers before the SDK reduces them to identity.
type logLeakSignedHeaders struct {
	path string
	mu   sync.Mutex
	wire http.Header
}

func (h *logLeakSignedHeaders) wrap(base http.RoundTripper) http.RoundTripper {
	if base == nil {
		base = http.DefaultTransport
	}
	return testlog.TransportFunc(func(r *http.Request) (*http.Response, error) {
		res, err := base.RoundTrip(r)
		if err == nil && r.URL.Path == h.path {
			h.mu.Lock()
			h.wire = res.Header.Clone()
			h.mu.Unlock()
		}
		return res, err
	})
}

func (h *logLeakSignedHeaders) findings(t *testing.T, s testlog.Sentinels, verified http.Header, identity string) []testlog.Finding {
	t.Helper()
	h.mu.Lock()
	defer h.mu.Unlock()
	require.NotEmpty(t, h.wire.Get("X-Bsv-Auth-Signature"))
	require.Equal(t, identity, verified.Get("X-Bsv-Auth-Identity-Key"))
	return append(s.InHeaders(h.wire), s.InHeaders(verified)...)
}
