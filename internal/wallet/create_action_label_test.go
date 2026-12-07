package wallet

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/BSVanon/Anvil/internal/nodeaction"
)

// POST /wallet/create-action refuses the node's reserved label with 400, so an
// operator action can never be reached by the node's runtime abort.
func TestCreateActionRefusesTheReservedNodeLabel(t *testing.T) {
	nw, _ := newStorageBroadcastWallet(t)
	mux := http.NewServeMux()
	nw.RegisterRoutes(mux, func(next http.HandlerFunc) http.HandlerFunc { return next })
	body := `{"description":"operator action","labels":["mine","` + nodeaction.Label + `"],"outputs":[]}`
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/wallet/create-action", strings.NewReader(body)))
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "reserved") {
		t.Fatalf("status=%d body=%s, want 400 naming the reserved label", rec.Code, rec.Body.String())
	}
	rec = httptest.NewRecorder()
	ok := `{"description":"operator action","labels":["mine"],"outputs":[]}`
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/wallet/create-action", strings.NewReader(ok)))
	if rec.Code == http.StatusBadRequest && strings.Contains(rec.Body.String(), "reserved") {
		t.Fatalf("an ordinary label was refused: %s", rec.Body.String())
	}
}
