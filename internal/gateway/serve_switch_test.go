package gateway

import (
	"encoding/hex"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/content"
	"github.com/BSVanon/Anvil/internal/ordtrack/ordtracktest"
	"github.com/bsv-blockchain/go-sdk/transaction"
)

// rawTxs is a content.TxSource over a fixed set of transactions.
type rawTxs map[string]string

func newRawTxs(txs ...*transaction.Transaction) rawTxs {
	m := rawTxs{}
	for _, tx := range txs {
		m[tx.TxID().String()] = hex.EncodeToString(tx.Bytes())
	}
	return m
}

func (m rawTxs) FetchRawTx(txid string) (string, error) {
	if h, ok := m[txid]; ok {
		return h, nil
	}
	return "", errors.New("unknown transaction")
}

// [content] serve governs only the API's /content routes: "off", or
// "scoped" to an index that admits nothing, refuses them, while a gateway
// site host still serves its site and the files in its own scope, through
// the same content server.
func TestServeSwitchLeavesSiteHostsAlone(t *testing.T) {
	w := ordtracktest.NewWallet(t)
	file := w.Fund(ordtracktest.Out{Sats: 1, Script: w.Inscription("text/plain", []byte("file"))})
	fileOp := file.TxID().String() + "_0"
	site := w.Fund(ordtracktest.Out{Sats: 1, Script: w.Inscription("text/html", []byte("<html>"+ref(fileOp)+"</html>"))})
	siteOp := site.TxID().String() + "_0"
	none := httptest.NewServer(http.NotFoundHandler())
	t.Cleanup(none.Close)
	cs := content.NewServer(none.URL, newRawTxs(file, site), nil, nil)
	api := http.NewServeMux()
	api.HandleFunc("GET /content/{origin}", cs.ServeContent)
	p, _, _ := newTestPolicy(t, "domain site.example.org\n", &fakeTXTLookup{records: []string{"ordfs=" + siteOp}})
	sh := NewSiteHandler(SiteHandlerConfig{Policy: p, Content: cs, ContentScope: "site", RootMaxAge: 30 * time.Second})
	empty := NewScopeIndex(ScopeIndexConfig{Content: cs}) // never run: admits nothing

	for _, mode := range []content.ServeMode{content.ServeOff, content.ServeScoped} {
		cs.SetServePolicy(mode, empty)
		for _, op := range []string{siteOp, fileOp} {
			rec := httptest.NewRecorder()
			api.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/content/"+op, nil))
			if rec.Code != http.StatusNotFound || rec.Body.String() != "content not found\n" {
				t.Fatalf("%s: API /content/%s: %d %q", mode, op, rec.Code, rec.Body.String())
			}
		}
		if rec := getSite(sh, "/"); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), fileOp) {
			t.Fatalf("%s: site root: %d %q", mode, rec.Code, rec.Body.String())
		}
		if rec := getSite(sh, "/content/"+fileOp); rec.Code != http.StatusOK || rec.Body.String() != "file" {
			t.Fatalf("%s: site file: %d %q", mode, rec.Code, rec.Body.String())
		}
	}
	if got := cs.ServeStatus()["refused"]; got != int64(2) {
		t.Fatalf("refused %v, want 2 for the scoped round", got)
	}
}

// On a site host, an outpoint outside the site's scope answers the same
// whether its transaction exists or not: same status, headers and body.
func TestSiteHostOutOfScopeMatchesMissing(t *testing.T) {
	w := ordtracktest.NewWallet(t)
	other := w.Fund(ordtracktest.Out{Sats: 1, Script: w.Inscription("text/plain", []byte("other"))})
	site := w.Fund(ordtracktest.Out{Sats: 1, Script: w.Inscription("text/html", []byte("<html>plain</html>"))})
	siteOp := site.TxID().String() + "_0"
	none := httptest.NewServer(http.NotFoundHandler())
	t.Cleanup(none.Close)
	cs := content.NewServer(none.URL, newRawTxs(other, site), nil, nil)
	p, _, _ := newTestPolicy(t, "domain site.example.org\n", &fakeTXTLookup{records: []string{"ordfs=" + siteOp}})
	sh := NewSiteHandler(SiteHandlerConfig{Policy: p, Content: cs, ContentScope: "site", RootMaxAge: 30 * time.Second})

	real := getSite(sh, "/content/"+other.TxID().String()+"_0")
	missing := getSite(sh, "/content/"+strings.Repeat("ab", 32)+"_0")
	if real.Code != http.StatusNotFound || real.Body.String() != "404 page not found\n" {
		t.Fatalf("out-of-scope = %d %q", real.Code, real.Body.String())
	}
	if real.Code != missing.Code || real.Body.String() != missing.Body.String() || !reflect.DeepEqual(real.Header(), missing.Header()) {
		t.Fatalf("out-of-scope %d %v %q differs from missing %d %v %q",
			real.Code, real.Header(), real.Body.String(), missing.Code, missing.Header(), missing.Body.String())
	}
}
