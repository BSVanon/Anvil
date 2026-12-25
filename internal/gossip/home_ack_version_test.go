package gossip

import (
	"encoding/json"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/envelope"
	"github.com/BSVanon/Anvil/internal/messaging"
)

// homeAckPair is two connected co-homes of one recipient; source records the
// acknowledgement pages it writes to target.
type homeAckPair struct {
	source, target *backupHomeMeshNode
	recipient      string
	server         *httptest.Server // source's mesh endpoint
	mu             sync.Mutex
	pages          [][]string
}

func (p *homeAckPair) sent() [][]string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([][]string(nil), p.pages...)
}

// newHomeAckPair connects source to a target that advertises statusVersion
// (0 for the current version) and waits until the connect-time work is idle.
func newHomeAckPair(t *testing.T, statusVersion int) *homeAckPair {
	t.Helper()
	keys := backupHomeKeys(t, 3)
	pair := &homeAckPair{
		source: newBackupHomeMeshNode(t, keys[0], 0),
		target: newBackupHomeMeshNode(t, keys[1], 0),
	}
	pair.target.manager.homeCopyAck.statusVersion = statusVersion
	record := signedExpiringHomeRecord(t, keys[2], sortedHomes(pair.source.identity, pair.target.identity),
		time.Now(), time.Now().Add(time.Hour))
	pair.recipient = record.Member
	for _, node := range []*backupHomeMeshNode{pair.source, pair.target} {
		if err := node.registry.Apply(t.Context(), record); err != nil {
			t.Fatal(err)
		}
	}
	pair.source.manager.applicationWriteHook = func(identity string, _ sendPath, payload []byte) {
		message, err := Decode(payload)
		if identity != pair.target.identity || err != nil || message.Type != MsgHomeAck {
			return
		}
		var ack HomeAckPayload
		if json.Unmarshal(message.Data, &ack) == nil {
			pair.mu.Lock()
			pair.pages = append(pair.pages, ack.MessageIDs)
			pair.mu.Unlock()
		}
	}
	server := httptest.NewServer(pair.source.manager.MeshHandler())
	t.Cleanup(server.Close)
	pair.server = server
	connectBackupNode(t, pair.target, server)
	waitForBackupPeerState(t, pair.source.manager, pair.target.identity, true)
	if statusVersion == 0 {
		statusVersion = privateHomeCopyAckVersion
	}
	waitForHomeVersion(t, pair.source.manager, pair.target.identity, statusVersion)
	waitForMesh(t, 5*time.Second, func() bool { return homeWorkersIdle(pair.source.manager) })
	return pair
}

// acknowledge holds one message at source and acknowledges it, with an ID that
// has a per-copy entry and one that is acknowledged while not held. It returns
// the entries and does not send them.
func (p *homeAckPair) acknowledge(t *testing.T) []string {
	t.Helper()
	id := strings.Repeat("i", 120)
	if _, err := p.source.store.Send(&messaging.Message{
		MessageID: id, Sender: p.source.identity, Recipient: p.recipient, MessageBox: "inbox", Body: "x",
	}, p.source.identity); err != nil {
		t.Fatal(err)
	}
	_, entries, err := p.source.store.AcknowledgeEntries(p.recipient, []string{id, "never-held"}, p.source.identity)
	if err != nil {
		t.Fatal(err)
	}
	return entries
}

// A co-home on home protocol version 1 (v3.9.0 and older) applies only bare
// IDs: it keeps any other entry as a junk ID, and a bare ID deletes any
// sender's copy of that ID and blocks a later send of it. It gets no
// acknowledgement entries at all, live or on catch-up; a version 2 co-home
// still gets them on both paths.
func TestHomeAckEntriesGoOnlyToCoHomesThatApplyThem(t *testing.T) {
	for _, tc := range []struct {
		name    string
		version int
		want    bool
	}{
		{"version 1 gets nothing", privateHomeProtocolVersion, false},
		{"version 2 gets the entries", privateHomeCopyAckVersion, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pair := newHomeAckPair(t, tc.version)
			entries := pair.acknowledge(t)
			pair.source.manager.BroadcastHomeAck(pair.recipient, entries)
			live := len(pair.sent())
			target, ok := pair.source.manager.targetForIdentity(pair.target.identity)
			if !ok {
				t.Fatal("target not connected")
			}
			if err := pair.source.manager.announcePrivateHomeAcks(target, nil); err != nil {
				t.Fatal(err)
			}
			pages := pair.sent()
			if !tc.want {
				if len(pages) != 0 {
					t.Fatalf("version %d co-home got acknowledgement pages %q, want none", tc.version, pages)
				}
				return
			}
			if live == 0 || len(pages) <= live {
				t.Fatalf("version 2 co-home got %d live and %d total pages, want both paths to send", live, len(pages))
			}
			for _, page := range pages {
				if len(page) != 2 {
					t.Fatalf("page = %q, want the per-copy entry and the up-to entry", page)
				}
				for _, entry := range page {
					if !strings.Contains(entry, "\x00") {
						t.Fatalf("version 2 co-home got bare entry %q, want a structured one", entry)
					}
				}
			}
		})
	}
}

// F2: the co-home's HomeStatus arrives while the acknowledgement pages are
// probed, after the version was read as unknown and before the status-owed
// flag is set. The status starts no catch-up then, so the pass that saw the
// version arrive sends the pages itself.
func TestHomeAckPassSendsWhenStatusArrivesDuringTheProbe(t *testing.T) {
	pair := newHomeAckPair(t, 0)
	entries := pair.acknowledge(t)
	if err := pair.source.store.ProtectAcknowledgementEntries(pair.recipient, entries,
		sortedHomes(pair.source.identity, pair.target.identity), envelope.EgressPublicOK, pair.source.identity); err != nil {
		t.Fatal(err)
	}
	// The window: connected, connect-time catch-up already ran, no status yet.
	pair.source.manager.mu.Lock()
	peer := pair.source.manager.peers[pair.target.identity]
	peer.privateHomeVersion = 0
	peer.privateHomeStatusOwed = false
	started := peer.privateHomeCatchUpStarted
	pair.source.manager.mu.Unlock()
	if !started {
		t.Fatal("the connect-time catch-up did not run")
	}
	status, err := json.Marshal(HomeStatusPayload{Version: privateHomeCopyAckVersion})
	if err != nil {
		t.Fatal(err)
	}
	hookRan := false
	pair.source.manager.homeAckProbeHook = func() {
		hookRan = true
		if err := pair.source.manager.onHomeStatus(pair.target.identity, status); err != nil {
			t.Error(err)
		}
	}
	target, ok := pair.source.manager.targetForIdentity(pair.target.identity)
	if !ok {
		t.Fatal("target not connected")
	}
	if err := pair.source.manager.announcePrivateHomeAcks(target, nil); err != nil {
		t.Fatal(err)
	}
	if !hookRan {
		t.Fatal("the probe found no acknowledgement page, so the window was not reached")
	}
	if got := pair.sent(); len(got) != 1 {
		t.Fatalf("acknowledgement pages sent in the pass = %d, want 1", len(got))
	}
}

// With no HomeStatus yet and no page owed, nothing is sent and the co-home is
// not flagged: the status then starts no extra catch-up (M10).
func TestHomeAckPassWithNoPagesDoesNotFlagStatusOwed(t *testing.T) {
	pair := newHomeAckPair(t, 0)
	pair.source.manager.mu.Lock()
	peer := pair.source.manager.peers[pair.target.identity]
	peer.privateHomeVersion = 0
	peer.privateHomeStatusOwed = false
	pair.source.manager.mu.Unlock()
	target, ok := pair.source.manager.targetForIdentity(pair.target.identity)
	if !ok {
		t.Fatal("target not connected")
	}
	if err := pair.source.manager.announcePrivateHomeAcks(target, nil); err != nil {
		t.Fatal(err)
	}
	pair.source.manager.mu.RLock()
	owed := peer.privateHomeStatusOwed
	pair.source.manager.mu.RUnlock()
	if owed {
		t.Fatal("a co-home owed no acknowledgements was flagged status-owed")
	}
	entries := pair.acknowledge(t)
	if err := pair.source.store.ProtectAcknowledgementEntries(pair.recipient, entries,
		sortedHomes(pair.source.identity, pair.target.identity), envelope.EgressPublicOK, pair.source.identity); err != nil {
		t.Fatal(err)
	}
	if err := pair.source.manager.announcePrivateHomeAcks(target, nil); err != nil {
		t.Fatal(err)
	}
	pair.source.manager.mu.RLock()
	owed = peer.privateHomeStatusOwed
	pair.source.manager.mu.RUnlock()
	if !owed {
		t.Fatal("a co-home owed acknowledgements was not flagged status-owed")
	}
	if got := pair.sent(); len(got) != 0 {
		t.Fatalf("pages sent before the status = %q, want none", got)
	}
}

// M9: a connected co-home whose HomeStatus has not arrived gets no entries,
// live or on catch-up: the form it applies is unknown.
func TestHomeAckSendsNothingBeforeTheCoHomeStatus(t *testing.T) {
	pair := newHomeAckPair(t, 0)
	pair.source.manager.mu.Lock()
	pair.source.manager.peers[pair.target.identity].privateHomeVersion = 0
	pair.source.manager.mu.Unlock()
	entries := pair.acknowledge(t)
	pair.source.manager.BroadcastHomeAck(pair.recipient, entries)
	target, ok := pair.source.manager.targetForIdentity(pair.target.identity)
	if !ok {
		t.Fatal("target not connected")
	}
	if err := pair.source.manager.announcePrivateHomeAcks(target, nil); err != nil {
		t.Fatal(err)
	}
	if got := pair.sent(); len(got) != 0 {
		t.Fatalf("pages sent to a co-home with no status = %q, want none", got)
	}
}
