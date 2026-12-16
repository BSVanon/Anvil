package api

import (
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/config"
	"github.com/BSVanon/Anvil/internal/envelope"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
)

func newCatalogSigner(t *testing.T) (*ec.PrivateKey, string) {
	t.Helper()
	key, err := ec.NewPrivateKey()
	if err != nil {
		t.Fatal(err)
	}
	return key, hex.EncodeToString(key.PubKey().Compressed())
}

func seedCatalogPublisher(t *testing.T, srv *Server, key *ec.PrivateKey, name, origin string, ts int64, private bool) {
	t.Helper()
	seedCatalogPublisherWithKeyEncoding(t, srv, key, key.PubKey().Compressed(), name, origin, ts, private)
}

func seedCatalogPublisherWithKeyEncoding(t *testing.T, srv *Server, key *ec.PrivateKey, pubkey []byte, name, origin string, ts int64, private bool) {
	t.Helper()
	env := &envelope.Envelope{
		Type: "data", Topic: "anvil:catalog", Timestamp: ts, Durable: true, Private: private,
		Payload: fmt.Sprintf(`{"name":%q,"content_origin":%q}`, name, origin),
	}
	env.Sign(key)
	env.Pubkey = hex.EncodeToString(pubkey)
	if err := srv.envelopeStore.Ingest(env); err != nil {
		t.Fatal(err)
	}
}

func requireCatalogResponse(t *testing.T, srv *Server, path string, status int, origin string) {
	t.Helper()
	w := getAsClient(t, srv, path, nil)
	wantLocation := ""
	if origin != "" {
		wantLocation = "/content/" + origin
	}
	if w.Code != status || w.Header().Get("Location") != wantLocation {
		t.Fatalf("%s = %d to %q, want %d to %q (%s)", path, w.Code, w.Header().Get("Location"), status, wantLocation, w.Body)
	}
}

func TestExplorerCatalogPublisher(t *testing.T) {
	pinned, pin := newCatalogSigner(t)
	other, otherPub := newCatalogSigner(t)
	name := config.ExplorerCatalogName
	appPath := "/app/" + url.PathEscape(strings.ToLower(name))
	srv := testServerWithConfig(t, func(cfg *ServerConfig) {
		cfg.ExplorerPublisher = strings.ToUpper(pin)
		cfg.ExplorerOrigin = "fallback"
		cfg.AppPublishers = map[string]string{name: otherPub}
	})
	base := time.Now().Unix() - 10
	seedCatalogPublisher(t, srv, other, name, "other", base+5, false)
	seedCatalogPublisher(t, srv, pinned, name, "private", base+6, true)
	requireCatalogResponse(t, srv, "/explorer", http.StatusFound, "fallback")
	requireCatalogResponse(t, srv, appPath, http.StatusNotFound, "")
	seedCatalogPublisher(t, srv, pinned, name, "old", base, false)
	seedCatalogPublisherWithKeyEncoding(t, srv, pinned, pinned.PubKey().Uncompressed(), name, "new", base+1, false)
	for _, tc := range []struct{ name, path string }{
		{"explorer", "/explorer"},
		{"reserved_name", appPath},
		{"publisher_selector", appPath + "?publisher=" + pin},
	} {
		t.Run(tc.name, func(t *testing.T) {
			requireCatalogResponse(t, srv, tc.path, http.StatusFound, "new")
		})
	}
	requireCatalogResponse(t, srv, appPath+"?publisher="+otherPub, http.StatusNotFound, "")

	srv.explorerPublisher = ""
	requireCatalogResponse(t, srv, "/explorer", http.StatusFound, "fallback")
	requireCatalogResponse(t, srv, appPath, http.StatusNotFound, "")
	requireCatalogResponse(t, srv, appPath+"?publisher="+pin, http.StatusNotFound, "")
}

func TestAppCatalogPublishers(t *testing.T) {
	first, firstPub := newCatalogSigner(t)
	second, secondPub := newCatalogSigner(t)
	private, privatePub := newCatalogSigner(t)
	const name, path = "demo", "/app/DEMO"
	srv := testServer(t)
	base := time.Now().Unix() - 10
	seedCatalogPublisher(t, srv, first, name, "old", base, false)
	seedCatalogPublisherWithKeyEncoding(t, srv, first, first.PubKey().Uncompressed(), name, "first", base+2, false)
	seedCatalogPublisher(t, srv, private, name, "private", base+3, true)
	requireCatalogResponse(t, srv, path, http.StatusFound, "first")
	seedCatalogPublisher(t, srv, second, name, "second-old", base+1, false)
	seedCatalogPublisher(t, srv, second, name, "second", base+4, false)
	seedCatalogPublisher(t, srv, first, name, "first-private", base+5, true)
	requireCatalogConflict(t, srv, path, []catalogPublisher{
		{Publisher: secondPub, ContentOrigin: "second"},
		{Publisher: firstPub, ContentOrigin: "first"},
	})
	requireCatalogResponse(t, srv, path+"?publisher="+strings.ToUpper(firstPub), http.StatusFound, "first")
	requireCatalogResponse(t, srv, path+"?publisher="+secondPub, http.StatusFound, "second")
	requireCatalogResponse(t, srv, path+"?publisher="+privatePub, http.StatusNotFound, "")
	for _, value := range []string{"", "bogus", "%zz", "02" + strings.Repeat("ff", 32), firstPub + "&publisher=" + secondPub} {
		requireCatalogResponse(t, srv, path+"?publisher="+value, http.StatusBadRequest, "")
	}

	srv.appPublishers = map[string]string{"Demo": firstPub}
	requireCatalogResponse(t, srv, path, http.StatusFound, "first")
	requireCatalogResponse(t, srv, path+"?publisher="+firstPub, http.StatusFound, "first")
	requireCatalogResponse(t, srv, path+"?publisher="+secondPub, http.StatusNotFound, "")
	srv.appPublishers["Demo"] = privatePub
	requireCatalogResponse(t, srv, path, http.StatusNotFound, "")
}

func TestAppCatalogPublisherConflictLimit(t *testing.T) {
	srv := testServer(t)
	base := time.Now().Unix() - 30
	var want []catalogPublisher
	for i := range 18 {
		signer, pub := newCatalogSigner(t)
		origin := fmt.Sprintf("origin-%d", i)
		seedCatalogPublisherWithKeyEncoding(t, srv, signer, signer.PubKey().Hybrid(), "demo", origin, base+int64(i), false)
		want = append(want, catalogPublisher{Publisher: pub, ContentOrigin: origin})
	}
	slices.Reverse(want)
	requireCatalogConflict(t, srv, "/app/demo", want[:16])
}

func requireCatalogConflict(t *testing.T, srv *Server, path string, want []catalogPublisher) {
	t.Helper()
	w := getAsClient(t, srv, path, nil)
	var body struct {
		Code       string             `json:"code"`
		Publishers []catalogPublisher `json:"publishers"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil || w.Code != http.StatusConflict ||
		body.Code != "ERR_APP_NAME_AMBIGUOUS" || !slices.Equal(body.Publishers, want) {
		t.Fatalf("catalog conflict = %d %s, want ERR_APP_NAME_AMBIGUOUS with %+v", w.Code, w.Body, want)
	}
}
