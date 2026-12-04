package goodneighbour

import (
	"context"
	"testing"

	"github.com/BSVanon/Anvil/internal/netguard/nettest"
)

func TestHeartbeatRequestUsesProxyInAllMode(t *testing.T) {
	nettest.ProveHTTP(t, "heartbeat", func(rawURL string) {
		(Heartbeat{}).request(context.Background(), rawURL)
	})
}
