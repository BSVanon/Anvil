package gossip

import (
	"encoding/json"
	"net/http/httptest"
	"sort"
	"sync"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/messaging"
)

// homeFrameCounter records application frames a manager writes, by
// destination and frame type. A bare home status (no applied entries) is the
// first frame of every catch-up pass, so it counts catch-up workers.
type homeFrameCounter struct {
	mu     sync.Mutex
	frames map[string]int
}

const bareHomeStatus = "bare_home_status"

func countHomeFrames(manager *Manager) *homeFrameCounter {
	counter := &homeFrameCounter{frames: make(map[string]int)}
	manager.applicationWriteHook = func(identity string, _ sendPath, payload []byte) {
		message, err := Decode(payload)
		if err != nil {
			return
		}
		kind := string(message.Type)
		if message.Type == MsgHomeStatus {
			var status HomeStatusPayload
			if json.Unmarshal(message.Data, &status) == nil && len(status.Applied) == 0 {
				kind = bareHomeStatus
			}
		}
		counter.mu.Lock()
		counter.frames[identity+"/"+kind]++
		counter.frames["*/"+kind]++
		counter.mu.Unlock()
	}
	return counter
}

// count returns the frames of kind written to identity ("*" for any peer).
func (c *homeFrameCounter) count(identity, kind string) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.frames[identity+"/"+kind]
}

func waitForHomeVersion(t *testing.T, manager *Manager, identity string, version int) {
	t.Helper()
	waitForMesh(t, 5*time.Second, func() bool {
		manager.mu.RLock()
		defer manager.mu.RUnlock()
		peer := manager.peers[identity]
		return peer != nil && peer.privateHomeVersion >= version
	})
}

func homeWorkersIdle(manager *Manager) bool {
	manager.homeWorkerMu.Lock()
	defer manager.homeWorkerMu.Unlock()
	return len(manager.homeWorkers) == 0
}

func homeCopyDebtItems(manager *Manager, identity string) int {
	manager.homeCopyAck.mu.Lock()
	defer manager.homeCopyAck.mu.Unlock()
	if peer := manager.homeCopyAck.peers[identity]; peer != nil {
		return len(peer.items)
	}
	return 0
}

func homePeerOwed(manager *Manager, identity string) bool {
	manager.homePeerMu.RLock()
	defer manager.homePeerMu.RUnlock()
	return manager.homePeerIsOwedLocked(identity)
}

// connectBH2Pair applies one current record naming both homes and connects
// target to source, then waits for both home statuses.
func connectBH2Pair(t *testing.T, source, target *bh2HomeNode, owner messaging.PrivateHomeRecord) {
	t.Helper()
	for _, node := range []*bh2HomeNode{source, target} {
		if err := node.registry.Apply(t.Context(), owner); err != nil {
			t.Fatal(err)
		}
	}
	server := httptest.NewServer(source.manager.MeshHandler())
	t.Cleanup(server.Close)
	connectBackupNode(t, target.backupHomeMeshNode, server)
	waitForBackupPeerState(t, source.manager, target.identity, true)
	waitForBackupPeerState(t, target.manager, source.identity, true)
}

func sortedHomes(identities ...string) []string {
	homes := append([]string(nil), identities...)
	sort.Strings(homes)
	return homes
}

// owedHomeCopyIDs returns the IDs of the items manager owes identity that
// match.
func owedHomeCopyIDs(manager *Manager, identity string, match func(homeCopyDebt) bool) []string {
	manager.homeCopyAck.mu.Lock()
	defer manager.homeCopyAck.mu.Unlock()
	var ids []string
	if peer := manager.homeCopyAck.peers[identity]; peer != nil {
		for id, debt := range peer.items {
			if match(debt) {
				ids = append(ids, id)
			}
		}
	}
	return ids
}

// setupItemFor matches a queue or feed setup item for box id.
func setupItemFor(id string) func(homeCopyDebt) bool {
	return func(debt homeCopyDebt) bool {
		return (debt.family == HomeCopyQueueSetup || debt.family == HomeCopyFeedSetup) && debt.key == id
	}
}

// assertRefusalKeepsDebt delivers a refusal (applied=false) for each owed
// item that match selects and fails if the refusal cleared any of them (D5).
func assertRefusalKeepsDebt(t *testing.T, manager *Manager, identity string, match func(homeCopyDebt) bool) {
	t.Helper()
	ids := owedHomeCopyIDs(manager, identity, match)
	if len(ids) == 0 {
		t.Fatal("no debt is held for the refused item")
	}
	refusals := make([]HomeCopyAckItem, 0, len(ids))
	for _, id := range ids {
		refusals = append(refusals, HomeCopyAckItem{ID: id, Applied: false})
	}
	raw, err := json.Marshal(HomeCopyAckPayload{Items: refusals})
	if err != nil {
		t.Fatal(err)
	}
	if err := manager.onHomeCopyAck(identity, raw); err != nil {
		t.Fatal(err)
	}
	if got := owedHomeCopyIDs(manager, identity, match); len(got) != len(ids) {
		t.Fatalf("a refusal cleared debt: %d of %d refused items still owed", len(got), len(ids))
	}
}
