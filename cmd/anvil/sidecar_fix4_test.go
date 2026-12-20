package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/BSVanon/Anvil/internal/overlay/declared"
	declaredlookup "github.com/BSVanon/Anvil/internal/overlay/declared/lookup"
	"github.com/BSVanon/Anvil/internal/overlay/lookupguard"
	"github.com/BSVanon/Anvil/internal/overlay/routeguard"
	"github.com/BSVanon/Anvil/internal/overlay/v3engine"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/stretchr/testify/require"
)

func TestBoundLegacyLookupContinuesAfterAbsentSelection(t *testing.T) {
	const count = 800
	body, tx := declaredKnobBEEF(t, count)
	txid := tx.TxID().String()
	selected := []string{txid + ".999"} // Absent selection before the delivered outputs.
	for i := range count {
		selected = append(selected, fmt.Sprintf("%s.%d", txid, i))
	}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/anvil/admit" {
			var request struct{ Outputs []uint32 }
			if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string][]uint32{"admit": request.Outputs})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string][]string{"outpoints": selected})
	}))
	defer upstream.Close()
	reg, _ := overlayDecisionRegistry(t, upstream.URL)
	topics := decisionTopics()
	topics["tm_bound"] = []byte(strings.Replace(string(topics["tm_bound"]), `"metadata":"omit"`,
		`"metadata":"fields","fields":[{"name":"value","literal":{"str":"`+strings.Repeat("x", 12<<10)+`"}}]`, 1))
	var service *declaredlookup.LookupService
	h, shim, _, _ := newDeclaredKnobEngineWithConfig(t, topics, nil, false, func(c *v3engine.Config) {
		c.Sidecars = reg
		c.OnDeclaredLoad = func(_ []declared.Loaded, _ []declared.Refused, services map[string]*declaredlookup.LookupService, _ map[string]bool) {
			service = services["ls_bound"]
		}
	})
	require.NotNil(t, service)
	metadataCalls := 0
	shim.Metadata = map[string]func(*transaction.Outpoint) (json.RawMessage, bool, error){
		"ls_bound": func(outpoint *transaction.Outpoint) (json.RawMessage, bool, error) {
			metadataCalls++
			return service.CompatibilityMetadata(outpoint)
		},
	}
	submitted := submitDecision(h, body, `["tm_bound"]`)
	require.Equal(t, http.StatusOK, submitted.Code, submitted.Body.String())

	query := func(cursor string) ([]int, string) {
		t.Helper()
		w := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/overlay/query", strings.NewReader(`{"service":"ls_bound","query":{}}`))
		req.Header.Set(lookupguard.CursorHeader, cursor)
		shim.Query(w, req)
		require.Equal(t, http.StatusOK, w.Code)
		require.LessOrEqual(t, int64(w.Body.Len()), routeguard.LookupAllowance)
		var result struct {
			Outputs []struct {
				Txid     string
				Vout     int
				Metadata struct{ Value string }
			}
		}
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &result))
		var indexes []int
		for _, item := range result.Outputs {
			require.Equal(t, txid, item.Txid)
			require.Len(t, item.Metadata.Value, 12<<10)
			indexes = append(indexes, item.Vout)
		}
		require.Empty(t, w.Header().Get(lookupguard.OmittedHeader))
		return indexes, w.Header().Get(lookupguard.CursorHeader)
	}
	first, cursor := query("")
	require.NotEmpty(t, first)
	require.Less(t, len(first), count)
	require.Equal(t, len(first)+1, metadataCalls)
	require.Equal(t, strconv.Itoa(len(first)+1), cursor)
	second, cursor := query(cursor)
	require.Empty(t, cursor)
	all := append(first, second...)
	require.Len(t, all, count)
	require.Equal(t, count+1, metadataCalls)
	for i, vout := range all {
		require.Equal(t, i, vout)
	}
}
