package api

import (
	"context"
	"errors"
	"fmt"
	"log"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/netguard"
	"github.com/BSVanon/Anvil/internal/ohttpgateway"
	"github.com/BSVanon/Anvil/internal/refusallog"
	"github.com/BSVanon/Anvil/internal/testlog"
	ohttp "github.com/chris-wood/ohttp-go"
	"github.com/stretchr/testify/require"
)

type logLeakProbe struct {
	id    string
	s     testlog.Sentinels
	found []testlog.Finding
}

func runLogLeakRouteMatrix(t *testing.T) {
	capture := testlog.Start(t)
	old := refusallog.SetDefault(refusallog.New(time.Nanosecond, nil))
	t.Cleanup(func() { refusallog.SetDefault(old) })
	netguard.SetRoundTripperForTest(t, testlog.TransportFunc(func(*http.Request) (*http.Response, error) {
		return nil, errors.New("route probe has no configured upstream")
	}))
	full := sidecarInventoryServerWithConfig(t, func(cfg *ServerConfig) {
		// Drive admission without making route coverage depend on wall-clock
		// refills of the shared auth bucket. GT-14 tests explicit rate limits.
		cfg.MessageboxRateBurst = 10_000
	})
	stores := testServer(t)
	addServerTestChain(t, stores, logLeakHeaderHeight)
	t.Cleanup(stores.Close)
	full.headerStore, full.proofStore, full.envelopeStore = stores.headerStore, stores.proofStore, stores.envelopeStore
	legacy := NewServer(ServerConfig{})
	t.Cleanup(legacy.Close)
	legacy.headerStore, legacy.proofStore, legacy.envelopeStore = stores.headerStore, stores.proofStore, stores.envelopeStore
	registered := sidecarRouteInventory(t, full, legacy)
	require.Empty(t, missingLogLeakRows(registered))
	legacyPatterns := testlog.MuxPatterns(t, legacy.mux)
	fullHandler, legacyHandler := full.Handler(), legacy.Handler()
	outer, fullInner := startLogLeakMatrixOHTTP(t, full, fullHandler, capture.ErrorLog())
	legacyOuter, legacyInner := startLogLeakMatrixOHTTP(t, legacy, legacyHandler, capture.ErrorLog())

	var probes []logLeakProbe
	for _, pattern := range slices.Sorted(maps.Keys(registered)) {
		row := logLeakRoutes[pattern]
		methods := []string{http.MethodGet, http.MethodPost}
		if verb, _, ok := strings.Cut(pattern, " "); ok && !slices.Contains(methods, verb) {
			methods = append(methods, verb)
		}
		for _, method := range methods {
			t.Run(pattern+"/"+method, func(t *testing.T) {
				direct := "GT-3/" + pattern + "/" + method
				probes = append(probes, runLogLeakProbe(t, fullHandler, row, pattern, method, direct, false, nil))
				probes = append(probes, runLogLeakProbe(t, fullHandler, row, pattern, method, direct+"/inner", false, fullInner))
				if slices.Contains(legacyPatterns, pattern) {
					direct += "/legacy"
					probes = append(probes, runLogLeakProbe(t, legacyHandler, row, pattern, method, direct, true, nil))
					probes = append(probes, runLogLeakProbe(t, legacyHandler, row, pattern, method, direct+"/inner", true, legacyInner))
				}
			})
		}
	}
	outer.Close()
	legacyOuter.Close()
	out := capture.Finish()
	visited := make(map[string]bool, len(probes))
	for _, probe := range probes {
		visited[probe.id] = true
		t.Run(probe.id, func(t *testing.T) {
			checkLogLeak(t, probe.id, append(probe.found, probe.s.InOutput(out)...))
		})
	}
	for key := range logLeakKnown {
		if strings.HasPrefix(key, "GT-3/") && !visited[key] {
			t.Errorf("baseline row %q did not run", key)
		}
	}
}

func runLogLeakProbe(t *testing.T, handler http.Handler, row logLeakRoute, pattern, method, id string, legacy bool,
	inner http.RoundTripper) logLeakProbe {
	t.Helper()
	s := testlog.For(id)
	path, body := row.request(method, pattern, s)
	if strings.Contains(pattern, "{height}") {
		s.RegisterExact("header height", fmt.Sprint(logLeakHeaderHeight))
	}
	if strings.Contains(pattern, "{vout}") {
		s.RegisterExact("spent output index", fmt.Sprint(logLeakSpentIndex))
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	r := httptest.NewRequestWithContext(ctx, method, "https://node.invalid"+path, strings.NewReader(body))
	setLogLeakHeaders(r, s)
	if inner != nil && (strings.HasSuffix(r.URL.Path, "/stream") || strings.HasSuffix(r.URL.Path, "/subscribe")) && method == http.MethodGet {
		r.Header.Set("Accept", "text/event-stream")
	}
	auditLogLeakRequest(t, r, &s)
	var response *http.Response
	if inner == nil {
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		response = w.Result()
	} else {
		var err error
		response, err = inner.RoundTrip(r)
		require.NoError(t, err)
	}
	result := logLeakResponse(t, response)
	contract := row.admission.response(method, legacy, inner != nil)
	_, routePath, qualified := strings.Cut(pattern, " ")
	if !qualified {
		routePath = pattern
	}
	contract.withHeaders(logLeakAdmissionHeaders(routePath, method, legacy, inner != nil).header(inner != nil)).
		check(t, response.StatusCode, response.Header, result, s)
	found := s.InHeaders(response.Header)
	if logLeakIs2xx(response.StatusCode) {
		fields := row.successFields
		if r.URL.Path == "/data" && method == http.MethodGet {
			fields = logLeakRoutes["GET /data"].successFields
		}
		found = append(found, successLeaks(s, []byte(result), fields)...)
	} else {
		found = append(found, s.Find("body", result)...)
	}
	return logLeakProbe{id: id, s: s, found: found}
}

func startLogLeakMatrixOHTTP(t *testing.T, srv *Server, handler http.Handler, errorLog *log.Logger) (*httptest.Server, http.RoundTripper) {
	t.Helper()
	installTestOHTTP(t, srv, ohttpgateway.Options{PerMinute: 10_000}, 0, 0)
	outer := httptest.NewUnstartedServer(handler)
	outer.Config.ErrorLog = errorLog
	outer.Start()
	t.Cleanup(outer.Close)
	return outer, ohttpTestTransport{
		gatewayURL: outer.URL,
		client:     ohttp.NewDefaultClient(ohttpPublicConfig(t, outer.URL)),
		outer:      outer.Client(),
	}
}
