package api

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/BSVanon/Anvil/internal/testlog"
	"github.com/stretchr/testify/require"
)

func checkLogLeak(t *testing.T, key string, found []testlog.Finding) {
	t.Helper()
	logLeakVisits.visit(key)
	testlog.Check(t, found, logLeakKnown[key]...)
}

func TestLogLeakGT1GR1InheritedAttributes(t *testing.T) {
	for _, name := range []string{"with", "group"} {
		t.Run(name, func(t *testing.T) {
			s := testlog.For("GT-1/" + name)
			capture := testlog.Start(t)
			handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				logger := slog.Default()
				if name == "group" {
					logger = logger.WithGroup("inherited")
				}
				logger = logger.With("route", r.PathValue("value"))
				testlog.DependencyRecord(logger)
				w.WriteHeader(http.StatusNoContent)
			})
			mux := http.NewServeMux()
			mux.Handle("GET /{value}", handler)
			w := httptest.NewRecorder()
			r := httptest.NewRequest(http.MethodGet, "/"+s.Path, nil)
			r.Pattern = "/{value}"
			auditLogLeakRequest(t, r, &s)
			mux.ServeHTTP(w, r)
			require.Equal(t, http.StatusNoContent, w.Code)
			out := capture.Finish()
			checkLogLeak(t, "GT-1/"+name, s.InOutput(out))
		})
	}
}

func TestLogLeakGT2GR1PlainDependencyTokens(t *testing.T) {
	s := testlog.For("GT-2")
	capture := testlog.Start(t)
	r := httptest.NewRequest(http.MethodGet, "/lookup?topic="+s.Query, nil)
	auditLogLeakRequest(t, r, &s)
	testlog.DependencyRecord(slog.Default(), slog.String("service", r.URL.Query().Get("topic")))
	checkLogLeak(t, "GT-2", s.InOutput(capture.Finish()))
}

func TestLogLeakGT3GR1CaptureStreams(t *testing.T) {
	t.Run("drain", func(t *testing.T) {
		capture := testlog.Start(t)
		s := testlog.For("GT-3/drain")
		payload := strings.Repeat(s.Body, 8192)
		_, err := fmt.Fprint(os.Stdout, payload)
		require.NoError(t, err)
		_, err = fmt.Fprint(os.Stderr, payload)
		require.NoError(t, err)
		log.Print(s.Referer)
		out := capture.Finish()
		require.Equal(t, payload, out.Stdout)
		require.Equal(t, payload, out.Stderr)
		require.Contains(t, out.Log, s.Referer)
	})
	runLogLeakRouteMatrix(t)
}

func TestLogLeakGT4GR8PanicPaths(t *testing.T) {
	t.Run("net/http", logLeakHTTPPanic)
	t.Run("legacy shim", logLeakLegacyPanic)
	t.Run("cached BEEF refresh", logLeakBEEFPanic)
	t.Run("OHTTP inner", logLeakOHTTPPanic)
	t.Run("decoder and cache boundaries", logLeakParserPanics)
	t.Run("doctor CORS", logLeakDoctorCORSPanic)
	t.Run("site DNS", logLeakSiteDNSPanic)
}

func logLeakHTTPPanic(t *testing.T) {
	s := testlog.For("GT-4/http")
	capture := testlog.Start(t)
	up := httptest.NewUnstartedServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { panic(s.Panic) }))
	up.Config.ErrorLog = capture.ErrorLog()
	up.Start()
	defer up.Close()
	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, up.URL, nil)
	auditLogLeakRequest(t, req, &s)
	clientReq, err := http.NewRequestWithContext(req.Context(), req.Method, req.URL.String(), nil)
	require.NoError(t, err)
	res, err := up.Client().Do(clientReq)
	if res != nil {
		res.Body.Close()
	}
	require.Error(t, err)
	up.Close()
	out := capture.Finish()
	require.Contains(t, out.Log, "panic serving")
	require.Contains(t, out.Log, "net/http.")
	checkLogLeak(t, "GT-4/http", s.InOutput(out))
}

func successLeaks(s testlog.Sentinels, body []byte, allowed []string) []testlog.Finding {
	if len(allowed) == 0 || !json.Valid(body) {
		return s.Find("body", string(body))
	}
	masked := bytes.Clone(body)
	for _, field := range allowed {
		path := strings.Split(field, ".")
		var want string
		switch path[len(path)-1] {
		case "txid", "hash", "block":
			want = s.TxID
		case "name":
			want = s.Form
		case "topic":
			want = s.Query
		case "domain", "entry":
			want = s.Path + ".example.org"
		case "graphID":
			want = s.TxID + ".0"
		case "height":
			want = fmt.Sprint(logLeakHeaderHeight)
		case "vout":
			want = fmt.Sprint(logLeakSpentIndex)
		default:
			continue
		}
		maskLogLeakField(masked, body, path, want)
	}
	return s.Find("body", string(masked))
}

// Read raw member spans so duplicate keys cannot hide an extra echo.
func maskLogLeakField(masked, raw []byte, path []string, want string) {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	token, _ := decoder.Token()
	if path[0] == "*" {
		if token != json.Delim('[') {
			return
		}
		for decoder.More() {
			var member json.RawMessage
			if decoder.Decode(&member) != nil {
				return
			}
			end := int(decoder.InputOffset())
			span := masked[end-len(member) : end]
			if len(path) == 1 {
				maskLogLeakString(span, member, want)
			} else {
				maskLogLeakField(span, member, path[1:], want)
			}
		}
		return
	}
	if token != json.Delim('{') {
		return
	}
	var field json.RawMessage
	var start, end, count int
	for decoder.More() {
		key, _ := decoder.Token()
		var member json.RawMessage
		if decoder.Decode(&member) != nil {
			return
		}
		if key == path[0] {
			count++
			field = member
			end = int(decoder.InputOffset())
			start = end - len(field)
		}
	}
	if count != 1 {
		return
	}
	if len(path) > 1 {
		maskLogLeakField(masked[start:end], field, path[1:], want)
		return
	}
	maskLogLeakString(masked[start:end], field, want)
}

func maskLogLeakString(masked, raw []byte, want string) {
	var value string
	if (json.Unmarshal(raw, &value) == nil && value == want) || (json.Valid(raw) && string(raw) == want) {
		for i := range masked {
			masked[i] = ' '
		}
		copy(masked, `""`)
	}
}

func missingLogLeakRows(registered map[string]bool) []string {
	var missing []string
	for _, pattern := range slices.Sorted(maps.Keys(registered)) {
		if logLeakRoutes[pattern].body == 0 {
			missing = append(missing, pattern)
		}
	}
	return missing
}

func TestLogLeakGT13GR6RouteCompleteness(t *testing.T) {
	full := sidecarInventoryServer(t)
	legacy := NewServer(ServerConfig{})
	t.Cleanup(legacy.Close)
	registered := sidecarRouteInventory(t, full, legacy)
	require.Empty(t, missingLogLeakRows(registered))
	for row := range logLeakRoutes {
		require.Contains(t, registered, row, "stale row")
	}
	full.Mux().HandleFunc("GET /route-without-capture", http.NotFound)
	require.Equal(t, []string{"GET /route-without-capture"}, missingLogLeakRows(sidecarRouteInventory(t, full, legacy)))
}

func TestLogLeakGT15GR2GR3OptedInPublicDetail(t *testing.T) {
	s := testlog.For("GT-15")
	capture := testlog.Start(t)
	// This is a planted fixture until the opt-in has a production caller.
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		detail := "upstream unavailable"
		if r.URL.Query().Has("public_extra_info") {
			detail = s.Upstream
		}
		writeError(w, http.StatusBadGateway, detail)
	})
	for _, opt := range []string{"", "?public_extra_info=" + s.Query} {
		w := httptest.NewRecorder()
		r := httptest.NewRequest(http.MethodGet, "/"+opt, nil)
		auditLogLeakRequest(t, r, &s)
		handler.ServeHTTP(w, r)
		require.Equal(t, http.StatusBadGateway, w.Code)
		testlog.RequireResponseJSON(t, w.Code, w.Result().Header, w.Body.Bytes())
		if opt == "" {
			testlog.Check(t, s.Find("body", w.Body.String()))
		} else {
			checkLogLeak(t, "GT-15", s.Find("body", w.Body.String()))
		}
	}
	testlog.Check(t, s.InOutput(capture.Finish()))
}

func TestLogLeakGT17GR1DebugChain(t *testing.T) {
	capture := testlog.Start(t)
	slog.Debug("debug capture probe")
	slog.Info("info capture probe")
	out := capture.Finish()
	require.Contains(t, out.Log, "level=DEBUG msg=\"debug capture probe\"")
	require.Contains(t, out.Log, "level=INFO msg=\"info capture probe\"")
}

func logLeakDirect(t *testing.T, handler http.Handler, method, path, body string, s testlog.Sentinels) *httptest.ResponseRecorder {
	t.Helper()
	w := httptest.NewRecorder()
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	setLogLeakHeaders(r, s)
	auditLogLeakRequest(t, r, &s)
	handler.ServeHTTP(w, r)
	testlog.RequireResponseJSON(t, w.Code, w.Result().Header, w.Body.Bytes())
	return w
}

func setLogLeakHeaders(r *http.Request, s testlog.Sentinels) {
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("Referer", "https://client.example/"+s.Referer)
}

func logLeakResponse(t *testing.T, w *http.Response) string {
	t.Helper()
	defer w.Body.Close()
	body, err := io.ReadAll(w.Body)
	require.NoError(t, err)
	testlog.RequireResponseJSON(t, w.StatusCode, w.Header, body)
	return string(body)
}

func requireLogLeakJSONEq(t *testing.T, want, body string) {
	t.Helper()
	require.NoError(t, testlog.ValidateJSON([]byte(body)))
	decode := func(value string) any {
		decoder := json.NewDecoder(strings.NewReader(value))
		decoder.UseNumber()
		var decoded any
		require.NoError(t, decoder.Decode(&decoded))
		return decoded
	}
	require.Equal(t, decode(want), decode(body))
}

func requireLogLeakRecorderJSON(t *testing.T, w *httptest.ResponseRecorder, want string) {
	t.Helper()
	require.Equal(t, []string{"application/json"}, w.Result().Header.Values("Content-Type"))
	requireLogLeakJSONEq(t, want, w.Body.String())
}
