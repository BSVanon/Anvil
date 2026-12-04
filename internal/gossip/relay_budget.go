package gossip

import (
	"sync"
	"time"

	"github.com/BSVanon/Anvil/internal/envelope"
)

const (
	unstoredRelayRate  = 10.0
	unstoredRelayBurst = 50
)

type unstoredRelayBucket struct {
	mu         sync.Mutex
	tokens     float64
	lastRefill time.Time
	dropped    int
	lastWarn   time.Time
	nowFunc    func() time.Time // injectable clock for tests; nil means time.Now
}

var relayForwardTestHook func(*Manager, string, MsgForwardPayload)

func relayBucketFor(m *Manager) *unstoredRelayBucket {
	return &m.unstoredRelay
}

func (m *Manager) allowUnstoredRelay() bool {
	bucket := relayBucketFor(m)
	bucket.mu.Lock()
	defer bucket.mu.Unlock()
	nowFunc := bucket.nowFunc
	if nowFunc == nil {
		nowFunc = time.Now
	}
	now := nowFunc()
	if bucket.lastRefill.IsZero() {
		bucket.tokens, bucket.lastRefill = unstoredRelayBurst, now
	}
	if elapsed := now.Sub(bucket.lastRefill).Seconds(); elapsed > 0 {
		bucket.tokens += elapsed * unstoredRelayRate
		if bucket.tokens > unstoredRelayBurst {
			bucket.tokens = unstoredRelayBurst
		}
		bucket.lastRefill = now
	}
	if bucket.tokens >= 1 {
		bucket.tokens--
		return true
	}
	bucket.dropped++
	if bucket.lastWarn.IsZero() || now.Sub(bucket.lastWarn) >= time.Minute {
		m.logger.Warn("forwarded message unstored relay budget exhausted", "dropped", bucket.dropped)
		bucket.dropped = 0
		bucket.lastWarn = now
	}
	return false
}

// relayMessageForward relays an incoming forward to the same authenticated,
// policy-compatible targets ForwardMessage uses. Called only for forwards onMsgForward (handlers_msg.go)
// decided to relay, per the "Forward received" table; this function does not
// itself re-check Home or any budget.
func (m *Manager) relayMessageForward(senderPKHex string, fwd MsgForwardPayload, floors ...envelope.EgressFloor) {
	floor := fwd.EgressFloor
	if floor != envelope.EgressMembersOnly && floor != envelope.EgressPublicOK {
		floor = envelope.EgressPublicOK
	}
	if len(floors) > 0 {
		floor = mergeHomeFloor(floor, floors[0])
	}
	fwd.EgressFloor = floor
	if relayForwardTestHook != nil {
		relayForwardTestHook(m, senderPKHex, fwd)
		return
	}
	payload, err := Encode(MsgForward, fwd)
	if err != nil {
		return
	}
	var homes []string
	if policy := m.messagingPolicySnapshot(); policy.PrivateHomes != nil {
		if claim, ok, claimErr := policy.PrivateHomes.Current(fwd.Message.Recipient); claimErr == nil && ok && containsHome(claim.Homes, m.ownIdentity()) {
			homes = claim.Homes
			m.markHomeOwed(fwd.Message.Recipient, homes, floor)
		}
	}
	targets := m.selectedForwardPeers(fwd.Message.Recipient, senderPKHex)
	m.sendPayloadToTargetsWithFloorReport(payload, targets, sendMessage, floor, func(peer string) {
		if containsHome(homes, peer) {
			m.markHomePeerOwed(fwd.Message.Recipient, peer, floor)
		}
	})
}
