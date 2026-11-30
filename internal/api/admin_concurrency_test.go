package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"sync"
	"testing"
)

func TestConcurrentAdminPeerAddsAllSurvive(t *testing.T) {
	store, _, _ := newAdminSettingsStore(t, nil, "", "")
	srv := NewServer(ServerConfig{AuthToken: "token", Admin: AdminConfig{Settings: store, Mode: "gateway"}})
	initial, err := srv.readAdminPeers()
	if err != nil {
		t.Fatal(err)
	}
	const count = 24
	var wait sync.WaitGroup
	errors := make(chan string, count)
	for i := 0; i < count; i++ {
		wait.Add(1)
		go func(index int) {
			defer wait.Done()
			prefix := "02"
			if index%2 != 0 {
				prefix = "03"
			}
			pubkey := fmt.Sprintf("%s%064x", prefix, index+1)
			body := fmt.Sprintf(`{"pubkey":%q,"mesh_url":%q,"overlay_url":%q}`,
				pubkey, fmt.Sprintf("wss://peer-%d.invalid/mesh", index), fmt.Sprintf("https://peer-%d.invalid", index))
			response := tokenAdminRequest(srv, http.MethodPost, "/admin/peers", "token", body)
			if response.Code != http.StatusOK {
				errors <- fmt.Sprintf("peer %d: %d %s", index, response.Code, response.Body.String())
			}
		}(i)
	}
	wait.Wait()
	close(errors)
	for message := range errors {
		t.Error(message)
	}
	response := tokenAdminRequest(srv, http.MethodGet, "/admin/peers", "token", "")
	var peers adminPeersResponse
	if err := json.Unmarshal(response.Body.Bytes(), &peers); err != nil {
		t.Fatal(err)
	}
	if len(peers.AllowedPeers) != len(initial.AllowedPeers)+count || len(peers.Seeds) != len(initial.Seeds)+count ||
		len(peers.NamedPeers) != len(initial.NamedPeers)+count || len(peers.HeaderFallbackPeers) != len(initial.HeaderFallbackPeers)+count {
		t.Fatalf("concurrent adds lost updates: %+v", peers)
	}
}
