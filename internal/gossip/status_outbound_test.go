package gossip

import (
	"net/http/httptest"
	"testing"
	"time"

	"github.com/bsv-blockchain/go-sdk/wallet"
)

// OperatorPeerList says which connections this node dialed: the dialing side
// sees its own URL and Outbound, the accepting side sees the endpoint the
// client chose (its websocket Origin) and not Outbound.
func TestOperatorPeerListMarksOnlyDialedConnectionsOutbound(t *testing.T) {
	mgrB := NewManager(ManagerConfig{Wallet: wallet.NewTestWalletForRandomKey(t), MaxSeen: 100})
	defer mgrB.Stop()
	ts := httptest.NewServer(mgrB.MeshHandler())
	defer ts.Close()
	wsURL := "ws" + ts.URL[len("http"):]
	mgrA := NewManager(ManagerConfig{Wallet: wallet.NewTestWalletForRandomKey(t), MaxSeen: 100})
	defer mgrA.Stop()
	if err := mgrA.ConnectPeer(t.Context(), wsURL); err != nil {
		t.Fatalf("ConnectPeer: %v", err)
	}
	var dialed, accepted []PeerInfo
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		dialed, accepted = mgrA.OperatorPeerList(), mgrB.OperatorPeerList()
		if len(dialed) == 1 && len(accepted) == 1 && dialed[0].Identity != "" && accepted[0].Identity != "" {
			break
		}
	}
	if len(dialed) != 1 || len(accepted) != 1 {
		t.Fatalf("peers: dialer %+v, acceptor %+v", dialed, accepted)
	}
	if !dialed[0].Outbound || dialed[0].Endpoint != wsURL {
		t.Errorf("dialer sees %+v, want Outbound at %s", dialed[0], wsURL)
	}
	if accepted[0].Outbound {
		t.Errorf("acceptor sees %+v as Outbound", accepted[0])
	}
	if got := mgrA.DialedPeers(); len(got) != 1 || got[0].Identity != dialed[0].Identity || !got[0].Outbound || got[0].Endpoint != wsURL {
		t.Errorf("dialer DialedPeers = %+v, want the one dialed connection", got)
	}
	if got := mgrB.DialedPeers(); len(got) != 0 {
		t.Errorf("acceptor DialedPeers = %+v, want none", got)
	}
}
