package headers

import (
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/p2p"
	"github.com/libsv/go-p2p/wire"
)

func TestSyncerOptionsReachP2PAndHTTPConsumers(t *testing.T) {
	s := NewSyncerWithOptions(nil, wire.MainNet, testLogger(), p2p.Options{DialTimeout: time.Second}, 2*time.Second)
	if s.p2pOptions.DialTimeout != time.Second || s.httpTimeout != 2*time.Second {
		t.Fatalf("options = %#v, %s", s.p2pOptions, s.httpTimeout)
	}
	if NewHTTPHeaderSourceWithTimeout("https://example.invalid", 2*time.Second).client.Timeout != 2*time.Second {
		t.Fatal("HTTP timeout not installed")
	}
}
