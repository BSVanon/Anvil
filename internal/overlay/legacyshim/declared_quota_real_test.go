package legacyshim_test

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/BSVanon/Anvil/internal/headers"
	"github.com/BSVanon/Anvil/internal/overlay/declared"
	declaredlookup "github.com/BSVanon/Anvil/internal/overlay/declared/lookup"
	"github.com/BSVanon/Anvil/internal/overlay/legacyshim"
	"github.com/BSVanon/Anvil/internal/overlay/overlaytest"
	anvilstorage "github.com/BSVanon/Anvil/internal/overlay/storage"
	"github.com/BSVanon/Anvil/internal/overlay/v3engine"
	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/syndtr/goleveldb/leveldb"
)

const realQuotaDeclaration = `{"anvil_topic":1,"member_match":"exact","manager":"tm_neutral","service":"ls_neutral","version":"1","documentation":"neutral","metadata":{"name":"neutral","shortDescription":"neutral"},"admission":{"scan":"all_outputs","rules":[{"name":"neutral","script":{"template":{"parts":[{"hex":"51"}]}},"captures":{},"checks":[],"admit":{"output":"self"}}],"spent_inputs":"remove"},"lookup":{"record":[],"indexes":[],"selectors":[],"combine":"and","require_selector":false,"exclusive":[],"order":{"mode":"primary_key"},"legacy":{"metadata":"omit"}}}`

func newRealQuotaShim(t *testing.T) (*legacyshim.Shim, *declaredlookup.LookupService) {
	t.Helper()
	root := t.TempDir()
	open := func(name string) *leveldb.DB {
		db, err := leveldb.OpenFile(filepath.Join(root, name), nil)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = db.Close() })
		return db
	}
	storageDB, lookupDB := open("storage"), open("lookup")
	topicsDir := filepath.Join(root, "topics")
	if err := os.MkdirAll(topicsDir, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(topicsDir, "tm_neutral.json"), []byte(realQuotaDeclaration), 0o640); err != nil {
		t.Fatal(err)
	}
	headersStore, err := headers.NewTestStore(filepath.Join(root, "headers"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = headersStore.Close() })
	overlaytest.SeedFundingBlock(t, headersStore)
	store := anvilstorage.New(storageDB)
	var service *declaredlookup.LookupService
	eng, err := v3engine.New(&v3engine.Config{
		Storage: store, HeadersStore: headersStore, LookupDB: lookupDB,
		HostingURL: "https://anvil.test", DeclaredDir: topicsDir, TopicMaxBytes: 1000,
		OnDeclaredLoad: func(_ []declared.Loaded, _ []declared.Refused, services map[string]*declaredlookup.LookupService, _ map[string]bool) {
			service = services["ls_neutral"]
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if service == nil {
		t.Fatal("declared lookup service was not loaded")
	}
	return &legacyshim.Shim{Engine: eng}, service
}

func realQuotaBEEF(t *testing.T, marker byte) []byte {
	t.Helper()
	locking := script.Script{script.OpTRUE}
	data := script.Script(append([]byte{script.OpFALSE, script.OpRETURN, script.OpPUSHDATA2, 0xb8, 0x0b}, make([]byte, 3000)...))
	data[len(data)-1] = marker
	tx := overlaytest.SpendingTx(t,
		&transaction.TransactionOutput{Satoshis: 1, LockingScript: &locking},
		&transaction.TransactionOutput{LockingScript: &data},
	)
	beef, err := transaction.NewBeefFromTransaction(tx)
	if err != nil {
		t.Fatal(err)
	}
	body, err := beef.AtomicBytes(tx.TxID())
	if err != nil {
		t.Fatal(err)
	}
	return body
}

func postRealQuotaBEEF(t *testing.T, shim *legacyshim.Shim, body []byte) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/overlay/submit", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/octet-stream")
	req.Header.Set("X-Topics", `["tm_neutral"]`)
	response := httptest.NewRecorder()
	shim.Submit(response, req)
	return response
}

func TestLegacySubmitRealEngineCountsStoredBytesRefusal(t *testing.T) {
	shim, service := newRealQuotaShim(t)
	if response := postRealQuotaBEEF(t, shim, realQuotaBEEF(t, 1)); response.Code != http.StatusOK {
		t.Fatalf("initial submit=%d %s", response.Code, response.Body.String())
	}
	response := postRealQuotaBEEF(t, shim, realQuotaBEEF(t, 2))
	var body struct {
		Status, Code, Description, Error string
	}
	if err := json.Unmarshal(response.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if response.Code != http.StatusInsufficientStorage || body.Status != "error" || body.Code != "topic_storage_full" || body.Description != "Declared topic storage quota is full." || body.Error != body.Description {
		t.Fatalf("quota-full response=%d %+v", response.Code, body)
	}
	if got := service.StoredBytesRefusals(); got != 1 {
		t.Fatalf("stored-bytes refusals=%d, want 1", got)
	}
}
