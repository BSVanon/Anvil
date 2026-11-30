package api

import (
	"net/http"
	"strings"
	"testing"
)

func TestAdminPeersMutateFourArraysThroughSettingsStore(t *testing.T) {
	first := "02" + strings.Repeat("11", 32)
	second := "03" + strings.Repeat("22", 32)
	extra := `[mesh]
seeds = ["wss://one.example/mesh"]
allowed_peers = ["` + first + `"]
[overlay]
named_peers = ["https://one.example"]
[bsv]
header_fallback_peers = ["https://one.example"]
`
	store, _, _ := newAdminSettingsStore(t, nil, "", extra)
	srv := NewServer(ServerConfig{AuthToken: "token", Admin: AdminConfig{Settings: store, Mode: "gateway"}})
	body := `{"pubkey":"` + second + `","mesh_url":"wss://two.example/mesh","overlay_url":"https://two.example"}`
	added := tokenAdminRequest(srv, http.MethodPost, "/admin/peers", "token", body)
	if added.Code != http.StatusOK || !strings.Contains(added.Body.String(), second) || !strings.Contains(added.Body.String(), `"applies":"restart"`) {
		t.Fatalf("peer add = %d %s", added.Code, added.Body.String())
	}
	for _, key := range adminPeerKeys {
		entry, err := store.Get(key)
		if err != nil || entry.Source != "overlay" || entry.Applies != "restart" {
			t.Fatalf("%s entry = %#v, err %v", key, entry, err)
		}
	}
	removed := tokenAdminRequest(srv, http.MethodDelete, "/admin/peers/"+second, "token", "")
	if removed.Code != http.StatusOK || strings.Contains(removed.Body.String(), second) {
		t.Fatalf("peer remove = %d %s", removed.Code, removed.Body.String())
	}
}
