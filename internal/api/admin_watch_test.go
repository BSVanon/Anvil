package api

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/content"
	"github.com/BSVanon/Anvil/internal/doctor"
	"github.com/BSVanon/Anvil/internal/fsutil"
	"github.com/BSVanon/Anvil/internal/sidecar"
	"github.com/BSVanon/Anvil/internal/sitewatch"
	"github.com/stretchr/testify/require"
)

const watchOperatorToken = "watch-operator-token"

func TestAdminWatchAdmission(t *testing.T) {
	srv := NewServer(ServerConfig{AuthToken: watchOperatorToken})
	t.Cleanup(srv.Close)
	control := newScopedFixture(t, srv, 0)
	caller := control.add(t, "watch-caller", []string{sidecar.ScopeAdminRead, sidecar.ScopeAdminWrite}, nil)
	for _, route := range []struct{ method, path string }{
		{http.MethodGet, "/admin/watch"}, {http.MethodPost, "/admin/watch/ack"},
	} {
		pattern := route.method + " " + route.path
		require.Contains(t, sidecarNotGrantable, pattern)
		require.Contains(t, brc31BodyRoutes, pattern)
		for _, method := range []string{http.MethodGet, http.MethodPost} {
			t.Run(method+route.path, func(t *testing.T) {
				for _, token := range []string{"", "wrong-token"} {
					refused := tokenAdminRequest(srv, method, route.path, token, "")
					require.Equal(t, http.StatusUnauthorized, refused.Code, refused.Body.String())
					require.NotContains(t, refused.Body.String(), "ERR_WATCH")
				}
				refused := control.call(t, caller, method, route.path, nil)
				require.Equal(t, http.StatusUnauthorized, refused.status, refused.body)
				require.Contains(t, refused.body, "ERR_SIDECAR_AUTH")
				if method != route.method {
					wrongMethod := tokenAdminRequest(srv, method, route.path, watchOperatorToken, "")
					require.Contains(t, []int{http.StatusMethodNotAllowed, http.StatusNotFound}, wrongMethod.Code)
				}
			})
		}
		req := httptest.NewRequest(http.MethodOptions, route.path, nil)
		req.Header.Set("Origin", "https://client.example")
		req.Header.Set("Access-Control-Request-Method", route.method)
		response := httptest.NewRecorder()
		srv.Handler().ServeHTTP(response, req)
		require.Equal(t, http.StatusNotFound, response.Code)
		require.Empty(t, response.Header().Get("Access-Control-Allow-Origin"))
	}
	status := tokenAdminRequest(srv, http.MethodGet, "/admin/watch", watchOperatorToken, "")
	require.Equal(t, http.StatusOK, status.Code)
	require.JSONEq(t, `{"sites":[]}`, status.Body.String())
	ack := postWatchAck(srv, `{"name":"missing.example","outpoint":"missing"}`)
	require.Equal(t, http.StatusNotFound, ack.Code)
	require.Contains(t, ack.Body.String(), "ERR_WATCH_UNKNOWN")
}

func TestAdminWatchAckResults(t *testing.T) {
	const name = "watched.example"
	origin, latest := watchTestPoint(1), watchTestPoint(2)
	var failAt fsutil.WriteStep
	store, err := sitewatch.Open(t.TempDir(), sitewatch.Config{
		Sites: map[string]sitewatch.SiteConfig{name: {Origin: origin}},
		Hold:  24 * time.Hour,
		Write: func(path string, raw []byte, opts fsutil.WriteOptions) error {
			opts.Before = func(step fsutil.WriteStep) error {
				if step == failAt {
					return errors.New("write failure")
				}
				return nil
			}
			return fsutil.WriteFileAtomic(path, raw, opts)
		},
	})
	require.NoError(t, err)
	require.NoError(t, store.Observe(name, sitewatch.Latest{Outpoint: origin}))
	require.NoError(t, store.Observe(name, sitewatch.Latest{Outpoint: latest, Seq: 1}))
	srv := newAdminWatchTestServer(t, sitewatch.NewRunner(store, sitewatch.RunnerConfig{}))
	valid := fmt.Sprintf(`{"name":%q,"outpoint":%q}`, name, latest)
	for _, tc := range []struct {
		label, body, code string
		status            int
	}{
		{"unknown", `{"name":"missing.example","outpoint":"unknown"}`, "ERR_WATCH_UNKNOWN", 404},
		{"stale", fmt.Sprintf(`{"name":%q,"outpoint":%q}`, name, origin), "ERR_WATCH_ACK_STALE", 409},
		{"malformed", valid[:len(valid)-1], "ERR_WATCH_ACK_INVALID", 400},
		{"trailing", valid + ` {}`, "ERR_WATCH_ACK_INVALID", 400},
		{"missing name", `{"outpoint":"here"}`, "ERR_WATCH_ACK_INVALID", 400},
		{"missing outpoint", `{"name":"watched.example"}`, "ERR_WATCH_ACK_INVALID", 400},
		{"empty name", `{"name":"","outpoint":"here"}`, "ERR_WATCH_ACK_INVALID", 400},
		{"empty outpoint", `{"name":"watched.example","outpoint":""}`, "ERR_WATCH_ACK_INVALID", 400},
		{"unknown field", valid[:len(valid)-1] + `,"extra":true}`, "ERR_WATCH_ACK_INVALID", 400},
		{"oversized", valid + strings.Repeat(" ", maxWatchAckBody), "ERR_WATCH_ACK_INVALID", 400},
	} {
		t.Run(tc.label, func(t *testing.T) {
			response := postWatchAck(srv, tc.body)
			require.Equal(t, tc.status, response.Code, response.Body.String())
			require.Contains(t, response.Body.String(), `"code":"`+tc.code+`"`)
		})
	}
	status := func() string {
		return tokenAdminRequest(srv, http.MethodGet, "/admin/watch", watchOperatorToken, "").Body.String()
	}
	before := status()
	failAt = fsutil.WriteFileSync
	failed := postWatchAck(srv, valid)
	require.Equal(t, http.StatusInternalServerError, failed.Code)
	require.Contains(t, failed.Body.String(), `"code":"ERR_WATCH_STATE"`)
	require.Equal(t, before, status(), "failed acknowledgement changed the version")

	failAt = fsutil.WriteDirSync
	uncertain := postWatchAck(srv, valid)
	require.Equal(t, http.StatusOK, uncertain.Code)
	require.JSONEq(t, `{"acked":true,"durable":false}`, uncertain.Body.String())
	require.Contains(t, status(), `"code":"state_unsure"`)
	failAt = ""
	require.NoError(t, store.Retry())
	repeat := postWatchAck(srv, valid)
	require.Equal(t, http.StatusOK, repeat.Code)
	require.JSONEq(t, `{"acked":true,"durable":true,"already":true}`, repeat.Body.String())
}

func TestAdminWatchSignedBodyLimit(t *testing.T) {
	_, identity, wallet := newKeyWallet(t)
	_, operator, operatorWallet := newKeyWallet(t)
	_, _, otherWallet := newKeyWallet(t)
	srv := NewServer(ServerConfig{Wallet: wallet, IdentityPub: identity, Admin: AdminConfig{
		OperatorKeys: []string{operator},
	}})
	t.Cleanup(srv.Close)
	payload := map[string]string{"name": "watched.example", "outpoint": strings.Repeat("x", maxWatchAckBody)}
	const path = "/admin/watch/ack"
	status, raw := directAdminFetch(t, directAdminClient(operatorWallet, srv), http.MethodPost, path, payload, nil)
	require.Equal(t, http.StatusBadRequest, status)
	require.Contains(t, raw, `"code":"ERR_WATCH_ACK_INVALID"`)
	status, raw = directAdminFetch(t, directAdminClient(otherWallet, srv), http.MethodPost, path, payload, nil)
	require.Equal(t, http.StatusForbidden, status)
	require.NotContains(t, raw, "ERR_WATCH")

	srv.admin.beforeAdminMu = func(*http.Request) { srv.admin.replaceOperatorKeys(nil) }
	payload["outpoint"] = watchTestPoint(1)
	status, raw = directAdminFetch(t, directAdminClient(operatorWallet, srv), http.MethodPost, path, payload, nil)
	require.Equal(t, http.StatusForbidden, status)
	require.NotContains(t, raw, "ERR_WATCH")
}

func TestAdminWatchStatusAndDoctorStateUnwritten(t *testing.T) {
	const name = "watched.example"
	origin, latest := watchTestPoint(1), watchTestPoint(2)
	now := time.Date(2026, 12, 31, 10, 0, 0, 0, time.UTC)
	store, err := sitewatch.Open(t.TempDir(), sitewatch.Config{
		Sites: map[string]sitewatch.SiteConfig{name: {Origin: origin}},
		Hold:  24 * time.Hour,
		Now:   func() time.Time { return now },
		Write: func(string, []byte, fsutil.WriteOptions) error { return errors.New("data directory unavailable") },
	})
	require.NoError(t, err)
	point := origin
	seq := 0
	var stop context.CancelFunc
	runner := sitewatch.NewRunner(store, sitewatch.RunnerConfig{
		Resolve: func(_ context.Context, _ string, requested int) (content.VersionLocation, error) {
			if stop != nil {
				stop()
				return content.VersionLocation{}, context.Canceled
			}
			if requested == 0 {
				return content.VersionLocation{Outpoint: origin, ContentOutpoint: origin}, nil
			}
			return content.VersionLocation{Outpoint: point, ContentOutpoint: point, Seq: seq}, nil
		},
	})
	srv := newAdminWatchTestServer(t, runner)
	status := func() string {
		rec := tokenAdminRequest(srv, http.MethodGet, "/admin/watch", watchOperatorToken, "")
		require.Equal(t, http.StatusOK, rec.Code)
		return rec.Body.String()
	}
	require.Contains(t, status(), `"last_pass":null,"complete":false`)
	runner.Pass(t.Context())
	point, seq = latest, 1
	runner.Pass(t.Context())
	require.JSONEq(t, fmt.Sprintf(`{"sites":[{"name":%q,"origin":%q,"latest":%q,"seq":1,"acked":%q,
		"unacked":[%q],"epoch":1,"state":"new_version","code":"state_unwritten","last_pass":"2026-12-31T10:00:00Z",
		"complete":true,"gateways":[]}]}`, name, origin, latest, origin, latest), status())
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	stop = cancel
	now = now.Add(time.Minute)
	runner.Pass(ctx)
	require.Contains(t, status(), `"state":"new_version","code":"state_unwritten","last_pass":"2026-12-31T10:01:00Z","complete":false`)

	report, _ := srv.collectAdminDoctor(t.Context(), false)
	for _, row := range report.Results {
		if row.ID == doctor.WatchSiteVersionID && row.Fields["host"] == name {
			require.Equal(t, doctor.Code("state_unwritten"), row.Code)
			return
		}
	}
	t.Fatal("doctor did not report the watched site")
}

func watchTestPoint(n int) string { return fmt.Sprintf("%064x_0", n) }

func newAdminWatchTestServer(t *testing.T, runner *sitewatch.Runner) *Server {
	t.Helper()
	srv := NewServer(ServerConfig{AuthToken: watchOperatorToken, Admin: AdminConfig{
		Watch: func() AdminWatch { return runner }, WatchDoctor: runner.DoctorResults,
	}})
	t.Cleanup(srv.Close)
	return srv
}

func postWatchAck(srv *Server, body string) *httptest.ResponseRecorder {
	return tokenAdminRequest(srv, http.MethodPost, "/admin/watch/ack", watchOperatorToken, body)
}
