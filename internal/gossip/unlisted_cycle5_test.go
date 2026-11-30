package gossip

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/bsv-blockchain/go-sdk/auth"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	sdkwallet "github.com/bsv-blockchain/go-sdk/wallet"

	"github.com/BSVanon/Anvil/internal/envelope"
)

func TestLocallyUnlistedCatchUpOmitsHeartbeatForOpenPeer(t *testing.T) {
	openKey, _ := ec.NewPrivateKey()
	localKey, _ := ec.NewPrivateKey()
	openID := fmt.Sprintf("%x", openKey.PubKey().Compressed())

	for _, test := range []struct {
		name          string
		allowedPeers  []string
		wantHeartbeat bool
	}{
		{name: "open peer"},
		{name: "allowed peer", allowedPeers: []string{openID}, wantHeartbeat: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			store, err := envelope.NewStore(t.TempDir(), 3600, 65536)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = store.Close() })

			heartbeat := &envelope.Envelope{Type: "data", Topic: "mesh:heartbeat", Payload: `{}`, Durable: true, Timestamp: time.Now().Unix()}
			heartbeat.Sign(localKey)
			ordinary := &envelope.Envelope{Type: "data", Topic: "mesh:data", Payload: `{"visible":true}`, Durable: true, Timestamp: heartbeat.Timestamp + 1}
			ordinary.Sign(localKey)
			for _, env := range []*envelope.Envelope{heartbeat, ordinary} {
				if err := store.Ingest(env); err != nil {
					t.Fatal(err)
				}
			}

			left, right := newMemoryHomeTransportPair()
			localPeer := auth.NewPeer(&auth.PeerOptions{Wallet: sdkwallet.NewTestWallet(t, localKey), Transport: left})
			openPeer := auth.NewPeer(&auth.PeerOptions{Wallet: sdkwallet.NewTestWallet(t, openKey), Transport: right})
			received := make(chan []byte, 1)
			openPeer.ListenForGeneralMessages(func(_ context.Context, _ *ec.PublicKey, payload []byte) error {
				received <- append([]byte(nil), payload...)
				return nil
			})
			if err := localPeer.Start(); err != nil {
				t.Fatal(err)
			}
			if err := openPeer.Start(); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = localPeer.Stop(); _ = openPeer.Stop() })

			manager := NewManager(ManagerConfig{Store: store, Unlisted: true, AllowedPeers: test.allowedPeers})
			manager.peers[openID] = &MeshPeer{Peer: localPeer, IdentityPK: openKey.PubKey(), admitted: true}
			raw, _ := json.Marshal(DataRequestPayload{Topic: "mesh", Limit: 10})
			if err := manager.onDataRequest(openID, openKey.PubKey(), raw); err != nil {
				t.Fatal(err)
			}

			select {
			case payload := <-received:
				message, err := Decode(payload)
				if err != nil || message.Type != MsgDataResponse {
					t.Fatalf("catch-up response type = %v, error = %v", message, err)
				}
				var response DataResponsePayload
				if err := json.Unmarshal(message.Data, &response); err != nil {
					t.Fatal(err)
				}
				gotHeartbeat, gotOrdinary := false, false
				for _, env := range response.Envelopes {
					gotHeartbeat = gotHeartbeat || env.Topic == "mesh:heartbeat"
					gotOrdinary = gotOrdinary || env.Topic == "mesh:data"
				}
				if gotHeartbeat != test.wantHeartbeat || !gotOrdinary {
					t.Fatalf("catch-up topics: heartbeat=%v ordinary=%v, want heartbeat=%v ordinary=true", gotHeartbeat, gotOrdinary, test.wantHeartbeat)
				}
			case <-time.After(time.Second):
				t.Fatal("timed out waiting for catch-up response")
			}
		})
	}
}

func TestHeartbeatFilteringActiveOnlyWithUnlistedState(t *testing.T) {
	manager := NewManager(ManagerConfig{})
	if manager.HeartbeatFilteringActive() {
		t.Fatal("default manager enabled heartbeat filtering")
	}
	manager.updateKnownUnlisted("peer", true, time.Now())
	if !manager.HeartbeatFilteringActive() {
		t.Fatal("known-unlisted state did not enable heartbeat filtering")
	}
	manager.updateKnownUnlisted("peer", false, time.Now())
	if manager.HeartbeatFilteringActive() {
		t.Fatal("cleared known-unlisted state left heartbeat filtering enabled")
	}
	if !NewManager(ManagerConfig{Unlisted: true}).HeartbeatFilteringActive() {
		t.Fatal("locally unlisted manager did not enable heartbeat filtering")
	}
}
