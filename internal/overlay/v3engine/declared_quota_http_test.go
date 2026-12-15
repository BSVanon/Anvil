package v3engine

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	declaredlookup "github.com/BSVanon/Anvil/internal/overlay/declared/lookup"
)

func TestQuotaFullSubmitReturnsCodedRefusal(t *testing.T) {
	large, small := submitQuotaTxs(t)
	probe := newStallingEngineQuota(t, nil, 0)
	if err := submitQuotaTx(t, probe.eng, large); err != nil {
		t.Fatal(err)
	}
	size, ok, err := probe.store.TopicStoredSize(commitDeclaredTopic)
	if err != nil || !ok || size.Bytes == 0 {
		t.Fatalf("probe size=%+v counted=%t err=%v", size, ok, err)
	}
	se := newStallingEngineQuota(t, nil, int64(size.Bytes))
	server := NewHandlers(se.eng)
	submit := func(txBody []byte) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, "/submit", bytes.NewReader(txBody))
		req.Header.Set("Content-Type", "application/octet-stream")
		req.Header.Set("x-topics", `["`+commitDeclaredTopic+`"]`)
		resp := httptest.NewRecorder()
		server.Submit(resp, req)
		return resp
	}
	if response := submit(encodeFixtureBEEF(t, large, true)); response.Code != http.StatusOK {
		t.Fatalf("initial submit = %d %s", response.Code, response.Body.String())
	}
	response := submit(encodeFixtureBEEF(t, small, true))
	if response.Code != http.StatusInsufficientStorage {
		t.Fatalf("quota-full submit = %d %s", response.Code, response.Body.String())
	}
	var body struct {
		Status, Code, Description, Error string
	}
	if err := json.Unmarshal(response.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if body.Status != "error" || body.Code != "topic_storage_full" || body.Description != "Declared topic storage quota is full." || body.Error != body.Description {
		t.Fatalf("quota-full response=%+v", body)
	}
	if bytes.Contains(response.Body.Bytes(), []byte(ErrDeclaredStorageFull.Error())) {
		t.Fatalf("quota-full response leaked raw error: %s", response.Body.String())
	}
	if got := se.declaredService.StoredBytesRefusals(); got != 1 {
		t.Fatalf("stored-bytes refusals=%d, want 1", got)
	}
	quotas := DeclaredTopicQuotasWithRefusals(se.store, []string{commitDeclaredTopic}, int64(size.Bytes), map[string]*declaredlookup.LookupService{commitDeclaredTopic: se.declaredService})
	if len(quotas) != 1 || quotas[0].IndexQuotaRefusals != 0 || quotas[0].StoredBytesRefusals != 1 {
		t.Fatalf("reported quota counters=%+v", quotas)
	}
}
