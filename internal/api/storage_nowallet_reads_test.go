package api

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/BSVanon/Anvil/internal/storage"
)

// noWalletStorageRoutes are the storage routes that need the BRC-31
// handshake, and the handshake itself.
var noWalletStorageRoutes = []struct{ method, path string }{
	{http.MethodPost, "/.well-known/auth"},
	{http.MethodPost, "/upload"},
	{http.MethodPost, "/renew"},
	{http.MethodGet, "/find"},
	{http.MethodGet, "/list"},
}

// On a node with no wallet the BRC-31 storage routes cannot authenticate, but
// they still answer a browser: the preflight passes and the answer carries
// CORS and a coded error, so a page reads "unavailable here" instead of a
// blocked request. The refusal text names no operator state.
func TestStorageRoutesWithoutWalletAnswerWithCORS(t *testing.T) {
	srv := testServer(t)
	if srv.nodeWallet != nil {
		t.Fatal("the fixture must have no node wallet")
	}
	store, _ := newStorageTestStore(t, nil)
	srv.SetStorage(store, store.Options())
	origin := map[string]string{"Origin": "https://app.example"}
	for _, route := range noWalletStorageRoutes {
		name := route.method + " " + route.path
		preflight := storageRequest(t, srv, http.MethodOptions, route.path, "", map[string]string{
			"Origin": "https://app.example", "Access-Control-Request-Method": route.method,
		})
		if preflight.Code != http.StatusNoContent {
			t.Errorf("preflight %s = %d, want 204", name, preflight.Code)
		}
		requireCORS(t, preflight, "preflight "+name)

		got := storageRequest(t, srv, route.method, route.path, "", origin)
		requireCORS(t, got, name)
		status, code, description := storageCodedError(t, got)
		if got.Code != http.StatusServiceUnavailable || status != "error" || code != "ERR_BRC31_UNAVAILABLE" {
			t.Errorf("%s = %d %s, want 503 ERR_BRC31_UNAVAILABLE", name, got.Code, got.Body.String())
		}
		if strings.Contains(strings.ToLower(description), "wallet") {
			t.Errorf("%s refusal %q states the node's wallet state", name, description)
		}
	}

	srv.SetStorage(nil, storage.Options{})
	for _, route := range noWalletStorageRoutes {
		name := route.method + " " + route.path
		got := storageRequest(t, srv, route.method, route.path, "", origin)
		requireCORS(t, got, "storage off "+name)
		if route.path == "/.well-known/auth" {
			continue // answered as a handshake, not a storage route: see the next test
		}
		if _, code, _ := storageCodedError(t, got); got.Code != http.StatusNotFound || code != "ERR_STORAGE_DISABLED" {
			t.Errorf("storage off %s = %d %s, want 404 ERR_STORAGE_DISABLED", name, got.Code, got.Body.String())
		}
	}
}

// The handshake is not a storage route: a no-wallet node answers it with
// handshake wording, 503 ERR_BRC31_UNAVAILABLE, with storage on and off, and
// the text does not speak of storage. The storage routes keep their answers.
func TestNoWalletHandshakeAnswersAsHandshake(t *testing.T) {
	srv := testServer(t)
	store, _ := newStorageTestStore(t, nil)
	for _, on := range []bool{true, false} {
		if on {
			srv.SetStorage(store, store.Options())
		} else {
			srv.SetStorage(nil, storage.Options{})
		}
		for _, method := range []string{http.MethodPost, http.MethodGet} {
			got := storageRequest(t, srv, method, "/.well-known/auth", "", map[string]string{"Origin": "https://app.example"})
			requireCORS(t, got, "handshake")
			_, code, description := storageCodedError(t, got)
			if got.Code != http.StatusServiceUnavailable || code != "ERR_BRC31_UNAVAILABLE" {
				t.Errorf("storage on=%v %s = %d %s, want 503 ERR_BRC31_UNAVAILABLE", on, method, got.Code, got.Body.String())
			}
			if strings.Contains(strings.ToLower(description), "storage") {
				t.Errorf("storage on=%v %s: handshake refusal %q speaks of storage", on, method, description)
			}
			if want := "Mutual authentication is not offered by this node."; description != want {
				t.Errorf("storage on=%v %s: handshake refusal %q, want exactly %q", on, method, description, want)
			}
		}
	}
	// A storage route still answers as one.
	got := storageRequest(t, srv, http.MethodGet, "/find", "", nil)
	if _, code, _ := storageCodedError(t, got); got.Code != http.StatusNotFound || code != "ERR_STORAGE_DISABLED" {
		t.Errorf("storage off GET /find = %d %s, want 404 ERR_STORAGE_DISABLED", got.Code, got.Body.String())
	}
}

// The no-wallet refusals share the messagebox rate limiter with the routes a
// wallet node mounts at the same paths.
func TestStorageRoutesWithoutWalletAreRateLimited(t *testing.T) {
	for _, route := range noWalletStorageRoutes {
		t.Run(route.method+route.path, func(t *testing.T) {
			srv := testServer(t)
			srv.messageboxLimiter = NewRateLimiterWithBurst(1, 1, false, 1)
			srv.mux = http.NewServeMux()
			srv.routes()
			store, _ := newStorageTestStore(t, nil)
			srv.SetStorage(store, store.Options())
			send := func() int {
				req := httptest.NewRequest(route.method, route.path, nil)
				req.RemoteAddr = "203.0.113.7:1234"
				w := httptest.NewRecorder()
				srv.Handler().ServeHTTP(w, req)
				return w.Code
			}
			if first := send(); first != http.StatusServiceUnavailable {
				t.Fatalf("first request = %d, want 503", first)
			}
			if second := send(); second != http.StatusTooManyRequests {
				t.Fatalf("second request = %d, want 429 from the shared limiter", second)
			}
		})
	}
}

// The service listing names only the storage routes the node can serve: a
// node with no wallet cannot answer the handshake upload and renew need.
func TestStorageListingOmitsRoutesTheNodeCannotServe(t *testing.T) {
	srv := testServer(t)
	store, _ := newStorageTestStore(t, nil)
	srv.SetStorage(store, store.Options())
	listing, _ := srv.publicServices()["storage"].(map[string]any)
	if listing["enabled"] != true || listing["quote"] == nil || listing["download"] == nil {
		t.Fatalf("no-wallet listing = %#v, want quote and download", listing)
	}
	for _, key := range []string{"upload", "renew", "find", "list"} {
		if listing[key] != nil {
			t.Errorf("no-wallet listing advertises %s = %v", key, listing[key])
		}
	}

	f := newStorageUploadFixture(t)
	listing, _ = f.srv.publicServices()["storage"].(map[string]any)
	for key, want := range map[string]string{"upload": "POST /upload", "renew": "POST /renew", "find": "GET /find", "list": "GET /list"} {
		if listing[key] != want {
			t.Errorf("wallet listing %s = %v, want %s", key, listing[key], want)
		}
	}
}
