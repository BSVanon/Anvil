package legacyshim

import (
	"bytes"
	"encoding/json"
	"net/http"
	"testing"

	"github.com/BSVanon/Anvil/internal/overlay/v3engine"
)

func TestDeclaredQuotaRefusalUsesStableCodedResponse(t *testing.T) {
	shim := &Shim{Engine: &scriptedEngine{submitErr: v3engine.ErrDeclaredStorageFull}}
	req, response := submitReq("tm_neutral")
	shim.Submit(response, req)
	var body struct {
		Status, Code, Description, Error string
	}
	if err := json.Unmarshal(response.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if response.Code != http.StatusInsufficientStorage || body.Status != "error" || body.Code != "topic_storage_full" || body.Description != "Declared topic storage quota is full." || body.Error != body.Description {
		t.Fatalf("quota-full response=%d %+v", response.Code, body)
	}
	if bytes.Contains(response.Body.Bytes(), []byte("declared topic stored-bytes quota exceeded")) {
		t.Fatalf("quota-full response leaked raw error: %s", response.Body.String())
	}
}
