package gossip

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"strings"
	"sync"
	"time"

	"github.com/BSVanon/Anvil/internal/envelope"
	"github.com/BSVanon/Anvil/internal/messaging"
)

const (
	MsgHomeCopyAck       MessageType = "home_copy_ack"
	maxHomeCopyAckItems              = maxHomeCopyItems
	maxHomeCopyDebtPeers             = 256
	maxHomeCopyDebtItems             = 20_000
	homeCopyRetryMaximum             = time.Hour
)

type HomeCopyAckItem struct {
	ID      string `json:"id"`
	Applied bool   `json:"applied"`
}

type HomeCopyAckPayload struct {
	Items []HomeCopyAckItem `json:"items"`
}

// homeCopyDebt is the identity of one owed item, never its body: a retry
// re-reads what is current from the store through a catch-up.
type homeCopyDebt struct {
	owner   string // the record member whose copy this is
	family  string
	key     string // box ID, message ID, or feed ID and post ID
	version uint64 // setup version; 0 for immutable items
	deleted bool   // a setup delete marker
	seen    uint64 // the copy pass counter when last sent or produced
}

type homeCopyPeerDebt struct {
	items        map[string]homeCopyDebt
	overflow     bool
	overflowSeen uint64        // the copy pass counter when overflow was last set
	scheduled    bool          // the peer's one retry timer is pending or running
	backoff      time.Duration // next retry delay, 1 minute doubling to 1 hour
}

type homeCopyAckState struct {
	mu        sync.Mutex
	wg        sync.WaitGroup
	peers     map[string]*homeCopyPeerDebt
	pass      uint64 // copy pass counter: raised as each catch-up pass starts
	retryBase time.Duration
	stopping  bool
	// statusVersion, when set, is the home protocol version this node
	// advertises instead of the current one. Tests use it to stand in for an
	// older co-home; an older version also sends no acknowledgements.
	statusVersion int
}

func (m *Manager) advertisedHomeVersion() int {
	if m.homeCopyAck.statusVersion > 0 {
		return m.homeCopyAck.statusVersion
	}
	return privateHomeCopyAckVersion
}

func prepareHomeCopyItem(item *HomeCopyItem) bool {
	_, ok := prepareHomeCopyDebt("", item)
	return ok
}

// prepareHomeCopyDebt sets item.ID and returns the item's identity as debt
// owed for owner.
func prepareHomeCopyDebt(owner string, item *HomeCopyItem) (homeCopyDebt, bool) {
	if item == nil {
		return homeCopyDebt{}, false
	}
	debt := homeCopyDebt{owner: strings.ToLower(owner), family: item.Family}
	var canonical []byte
	switch item.Family {
	case HomeCopyMessageBox, HomeCopyQueueData:
		var copy messaging.HomeMessageCopy
		if json.Unmarshal(item.Data, &copy) != nil {
			return homeCopyDebt{}, false
		}
		debt.key = copy.MessageID
		copy.EgressFloor = envelope.EgressPublicOK
		canonical, _ = json.Marshal(copy)
	case HomeCopyQueueSetup, HomeCopyFeedSetup:
		var wire homeSetupWire
		if json.Unmarshal(item.Data, &wire) != nil {
			return homeCopyDebt{}, false
		}
		debt.key, debt.version, debt.deleted = wire.Setup.ID, wire.Setup.Version, wire.Setup.Deleted
		wire.EgressFloor, wire.Setup.EgressFloor = envelope.EgressPublicOK, envelope.EgressPublicOK
		canonical, _ = json.Marshal(wire)
	case HomeCopyFeedData:
		var wire homeFeedWire
		if json.Unmarshal(item.Data, &wire) != nil {
			return homeCopyDebt{}, false
		}
		debt.key = wire.Feed.Feed + "/" + wire.Feed.DeletedID
		if wire.Feed.Post != nil {
			debt.key = wire.Feed.Feed + "/" + wire.Feed.Post.ID
		}
		wire.EgressFloor, wire.Feed.EgressFloor = envelope.EgressPublicOK, envelope.EgressPublicOK
		canonical, _ = json.Marshal(wire)
	default:
		return homeCopyDebt{}, false
	}
	digest := sha256.Sum256(append(append([]byte(item.Family), 0), canonical...))
	item.ID = hex.EncodeToString(digest[:])
	return debt, true
}

func (m *Manager) onHomeCopyAck(sender string, raw json.RawMessage) error {
	if len(raw) > maxHomeStatusPayload || !m.peerSupportsHomeCopyAck(sender) {
		return nil
	}
	var payload HomeCopyAckPayload
	if json.Unmarshal(raw, &payload) != nil || len(payload.Items) == 0 || len(payload.Items) > maxHomeCopyAckItems {
		return nil
	}
	sender = strings.ToLower(sender)
	var cleared []homeCopyDebt
	m.homeCopyAck.mu.Lock()
	peer := m.homeCopyAck.peers[sender]
	if peer != nil {
		for _, ack := range payload.Items {
			if !ack.Applied || len(ack.ID) != sha256.Size*2 {
				continue
			}
			if debt, ok := peer.items[ack.ID]; ok {
				cleared = append(cleared, debt)
				delete(peer.items, ack.ID)
			}
		}
		if len(cleared) > 0 && !peer.owes() {
			// An applied acknowledgement that empties the debt is the only
			// thing that resets the backoff.
			peer.backoff = 0
		}
		if peer.idle() {
			delete(m.homeCopyAck.peers, sender)
		}
	}
	m.homeCopyAck.mu.Unlock()
	for _, debt := range cleared {
		m.acknowledgeHomeCopyDebt(debt, sender)
		m.clearHomeOwnerOwed(debt.owner, sender)
	}
	return nil
}

func (m *Manager) acknowledgeHomeCopyDebt(debt homeCopyDebt, peer string) {
	if m.capboxStore == nil || !debt.deleted || debt.family != HomeCopyQueueSetup && debt.family != HomeCopyFeedSetup {
		return
	}
	policy := m.messagingPolicySnapshot()
	var homes []string
	if policy.PrivateHomes != nil {
		if claim, ok, err := policy.PrivateHomes.Current(debt.owner); err == nil && ok {
			homes = claim.Homes
		}
	}
	_ = m.capboxStore.AcknowledgeHomeSetupDelete(debt.owner, debt.key, peer, homes, []string{m.ownIdentity()})
}

func (m *Manager) sendHomeCopyAck(sender string, items []HomeCopyAckItem) {
	if len(items) == 0 || m.advertisedHomeVersion() < privateHomeCopyAckVersion || !m.peerSupportsHomeCopyAck(sender) {
		return
	}
	target, ok := m.targetForIdentity(sender)
	if !ok {
		return
	}
	payload, err := Encode(MsgHomeCopyAck, HomeCopyAckPayload{Items: items})
	if err == nil {
		_ = m.sendApplication(target.identity, sendHomeRecord, target.peer, target.identityPK, payload, target.ctx)
	}
}
