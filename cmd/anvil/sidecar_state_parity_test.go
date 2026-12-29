package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/BSVanon/Anvil/internal/api"
	"github.com/BSVanon/Anvil/internal/headers"
	"github.com/BSVanon/Anvil/internal/sidecar"
	"github.com/stretchr/testify/require"
)

type sidecarWireObservation struct {
	Label   string
	Code    int
	Headers http.Header
	Bytes   string
}

func TestSidecarStateWireFixture(t *testing.T) {
	dir := t.TempDir()
	reg := sidecar.New(dir, nil)
	headerStore, err := headers.NewTestStore(filepath.Join(dir, "headers"))
	require.NoError(t, err)
	t.Cleanup(func() { headerStore.Close() })
	srv := api.NewServer(api.ServerConfig{AuthToken: "operator-token", HeaderStore: headerStore})
	t.Cleanup(srv.Close)
	srv.SetSidecars(reg)
	server := httptest.NewServer(srv.Handler())
	t.Cleanup(server.Close)

	conf := filepath.Join(dir, "anvil.toml")
	require.NoError(t, os.WriteFile(conf, []byte(fmt.Sprintf("[node]\ndata_dir = %q\napi_listen = %q\n[api]\nauth_token = %q\n",
		dir, strings.TrimPrefix(server.URL, "http://"), "operator-token")), 0600))
	const route = "/admin/sidecars"
	var observations []sidecarWireObservation
	request := func(label, method, path, body, token string, status int) {
		t.Helper()
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("X-Anvil-Auth", token)
		req.Header.Set("Origin", "https://example.test")
		req.Header.Set("Access-Control-Request-Method", "GET")
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		if status != 0 {
			require.Equal(t, status, rec.Code, rec.Body.String())
		}
		response := rec.Body.String()
		if path == "/mesh/nodes" {
			response = regexp.MustCompile(`"last_seen":"[^"]+"`).ReplaceAllString(response, `"last_seen":"fixture-clock"`)
		}
		if path == "/mesh/nodes" || path == "/.well-known/anvil" {
			response = maskWireVersion(response)
		}
		observations = append(observations, sidecarWireObservation{label, rec.Code, rec.Result().Header, response})
	}
	cli := func(normalizeSecret bool, args ...string) {
		t.Helper()
		out := captureStdout(t, func() { cmdSidecar(append(args, "--config", conf)) })
		if normalizeSecret {
			var parsed map[string]string
			require.NoError(t, json.Unmarshal([]byte(out), &parsed))
			require.Len(t, parsed["secret"], 64)
			require.True(t, parsed["secret"] != strings.Repeat("1", 64))
			out = strings.Replace(out, parsed["secret"], strings.Repeat("0", 64), 1)
		}
		observations = append(observations, sidecarWireObservation{Label: "cli " + args[0], Bytes: out})
	}
	require.NoError(t, reg.Load())
	request("unused", "GET", route, "", "operator-token", 200)
	for _, path := range []string{"/mesh/nodes", "/.well-known/anvil", "/.well-known/x402", "/svc/unused/"} {
		request("unused "+path, "GET", path, "", "", 0)
	}
	cli(false, "list", "--json")
	observations = append(observations, captureUnusedSidecarWire(t, reg, headerStore, conf)...)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "sidecars.json"), []byte(`[{"name":"worker","upstream":"http://127.0.0.1:1","advertise":false}]`), 0600))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "sidecar-secrets.json"), []byte(`{"worker":"`+strings.Repeat("1", 64)+`"}`), 0600))
	require.NoError(t, reg.Load())

	request("list", "GET", route, "", "operator-token", 200)
	request("denied", "GET", route, "", "wrong-token", 401)
	request("preflight", "OPTIONS", route, "", "", 0)
	cli(false, "list")
	cli(false, "status", "worker", "--json")
	cli(false, "secret", "worker", "--json")
	cli(true, "rotate-secret", "worker", "--json")
	request("add", "POST", route, `{"name":"other","upstream":"http://127.0.0.1:2"}`, "operator-token", 200)
	request("duplicate", "POST", route, `{"name":"other","upstream":"http://127.0.0.1:2"}`, "operator-token", 400)
	request("set", "PUT", route+"/worker", `{"name":"worker","upstream":"http://127.0.0.1:3","description":"updated"}`, "operator-token", 200)
	cli(false, "status", "worker")
	request("remove", "DELETE", route+"/worker", "", "operator-token", 200)
	request("list after remove", "GET", route, "", "operator-token", 200)
	input := filepath.Join(dir, "entry.json")
	require.NoError(t, os.WriteFile(input, []byte(`{"name":"third","upstream":"http://127.0.0.1:4"}`), 0600))
	cli(false, "add", input, "--json")
	cli(false, "set", "third", input)
	cli(false, "remove", "third", "--json")
	for i := range observations {
		maskCompleteLookupCORS(observations[i].Headers)
	}
	data, err := json.MarshalIndent(observations, "", "  ")
	require.NoError(t, err)
	data = append(data, '\n')
	// To regenerate, copy the capture tests into a checkout of 360a36d2 and
	// run this test with ANVIL_SIDECAR_WIRE_FIXTURE set to the output path.
	if path := os.Getenv("ANVIL_SIDECAR_WIRE_FIXTURE"); path != "" {
		require.NoError(t, os.WriteFile(path, data, 0600))
		return
	}
	golden, err := os.ReadFile("testdata/sidecar_state_wire_360a36d2.json")
	require.NoError(t, err)
	golden = maskGoldenVersion(t, golden)
	if string(data) != string(golden) {
		var want []sidecarWireObservation
		require.NoError(t, json.Unmarshal(golden, &want))
		require.Len(t, observations, len(want))
		for i := range want {
			require.Equal(t, want[i], observations[i], "wire observation %d", i)
		}
		t.Fatal("wire golden formatting differs")
	}
}

// wireVersion is the node's own release version in the /mesh/nodes and
// /.well-known/anvil answers. It changes with every release, so the fixture
// (recorded at 360a36d2, v3.10.1) pins the wire shape with it masked.
var wireVersion = regexp.MustCompile(`"version":"[0-9]+\.[0-9]+\.[0-9]+"`)

func maskWireVersion(body string) string {
	return wireVersion.ReplaceAllString(body, `"version":"fixture-version"`)
}

// maskGoldenVersion masks the version in the recorded observations the same
// way and re-encodes them in the fixture's own format.
func maskGoldenVersion(t *testing.T, golden []byte) []byte {
	t.Helper()
	var recorded []sidecarWireObservation
	require.NoError(t, json.Unmarshal(golden, &recorded))
	for i := range recorded {
		if strings.HasSuffix(recorded[i].Label, " /mesh/nodes") || strings.HasSuffix(recorded[i].Label, " /.well-known/anvil") {
			recorded[i].Bytes = maskWireVersion(recorded[i].Bytes)
		}
	}
	out, err := json.MarshalIndent(recorded, "", "  ")
	require.NoError(t, err)
	return append(out, '\n')
}

// maskCompleteLookupCORS removes the three CORS names complete lookup answers
// added after this golden was captured, as the lookup goldens do
// (internal/api/lookup_legacy_golden_test.go), so the side-car wire stays pinned.
func maskCompleteLookupCORS(headers http.Header) {
	if allow := headers.Get("Access-Control-Allow-Headers"); allow != "" {
		headers.Set("Access-Control-Allow-Headers", strings.ReplaceAll(allow, ", X-Overlay-Want-Complete", ""))
	}
	if expose := headers.Get("Access-Control-Expose-Headers"); expose != "" {
		headers.Set("Access-Control-Expose-Headers", strings.ReplaceAll(expose, ", X-Overlay-Complete, X-Overlay-Total", ""))
	}
}
