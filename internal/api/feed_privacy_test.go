package api

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/capbox"
	"github.com/BSVanon/Anvil/internal/envelope"
	"github.com/BSVanon/Anvil/internal/gossip"
	"github.com/BSVanon/Anvil/internal/headers"
	"github.com/BSVanon/Anvil/internal/messaging"
	"github.com/BSVanon/Anvil/internal/spv"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	sdkwallet "github.com/bsv-blockchain/go-sdk/wallet"
)

// TestFeedPostsNeverReachASecondNode is the FD acceptance test for "a second
// node never receives a post": node A serves a feed, meshed with node B
// through a byte-capturing proxy. A post, a plain read and a stream leave
// nothing on B, nothing in any mesh frame, and no secret, client address or
// post text in A's logs or databases.
func TestFeedPostsNeverReachASecondNode(t *testing.T) {
	logs := &lockedBuffer{}
	logger := slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	previous := slog.Default()
	slog.SetDefault(logger)
	t.Cleanup(func() { slog.SetDefault(previous) })

	open := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	var closers []func()
	closeAll := sync.OnceFunc(func() {
		for i := len(closers) - 1; i >= 0; i-- {
			closers[i]()
		}
	})
	t.Cleanup(closeAll)

	rootA := t.TempDir()
	keyA, hexA, walletA := newKeyWallet(t)
	hsA, err := headers.NewTestStore(filepath.Join(rootA, "headers"))
	open(err)
	psA, err := spv.NewProofStore(filepath.Join(rootA, "proofs"))
	open(err)
	envA, err := envelope.NewStore(filepath.Join(rootA, "envelopes"), 3600, 65536)
	open(err)
	msA, err := messaging.NewStore(filepath.Join(rootA, "messages"), messaging.Options{TTLSeconds: 86400})
	open(err)
	cbA, err := capbox.Open(filepath.Join(rootA, "capbox"), capbox.Options{})
	open(err)
	cbA.SetFeeds(capbox.FeedOptions{})
	closers = append(closers, func() { hsA.Close() }, func() { psA.Close() }, func() { envA.Close() },
		func() { msA.Close() }, func() { cbA.Close() })
	mgrA := gossip.NewManager(gossip.ManagerConfig{
		Wallet: sdkwallet.NewTestWallet(t, keyA), Store: envA, LocalInterests: []string{""},
		MaxSeen: 100, IdentityKey: keyA, Logger: logger,
	})
	mgrA.SetMsgStore(msA)
	srvA := NewServer(ServerConfig{
		HeaderStore: hsA, ProofStore: psA, EnvelopeStore: envA, Validator: spv.NewValidator(hsA),
		GossipMgr: mgrA, AuthToken: "test-operator-token", IdentityPub: hexA, MsgStore: msA,
		Wallet: walletA, Logger: logger,
	})
	srvA.SetQueues(cbA)
	apiA := httptest.NewServer(srvA.Handler())
	meshA := httptest.NewServer(mgrA.MeshHandler())
	closers = append(closers, mgrA.Stop, srvA.Close, apiA.Close, meshA.Close)

	mesh := newMeshCapture(t, strings.TrimPrefix(meshA.URL, "http://"))
	closers = append(closers, mesh.Close)
	rootB := t.TempDir()
	keyB, _ := ec.NewPrivateKey()
	envB, err := envelope.NewStore(filepath.Join(rootB, "envelopes"), 3600, 65536)
	open(err)
	msB, err := messaging.NewStore(filepath.Join(rootB, "messages"), messaging.Options{TTLSeconds: 86400})
	open(err)
	closers = append(closers, func() { envB.Close() }, func() { msB.Close() })
	mgrB := gossip.NewManager(gossip.ManagerConfig{
		Wallet: sdkwallet.NewTestWallet(t, keyB), Store: envB, LocalInterests: []string{""},
		MaxSeen: 100, IdentityKey: keyB, Logger: logger,
	})
	mgrB.SetMsgStore(msB)
	closers = append(closers, mgrB.Stop)
	if err := mgrB.ConnectPeer(t.Context(), "ws://"+mesh.addr); err != nil {
		t.Fatalf("connect B to A: %v", err)
	}
	waitForQueueCondition(t, func() bool { return mgrA.PeerCount() == 1 && mgrB.PeerCount() == 1 }, "the two nodes to peer")

	_, ownerHex, owner := newKeyWallet(t)
	rig := &feedRig{&queueRig{ts: apiA}}
	feed := rig.createFeed(t, owner, nil)
	member, secret := rig.issue(t, owner, feed)
	const clientIP = "203.0.113.88"
	const agent = "feed-privacy-agent-4c1e"
	postMarker := "feed-privacy-post-" + feed[:8]
	rig.post(t, owner, feed, postMarker+"-1")

	get := func(accept string) []byte {
		ctx, cancel := context.WithTimeout(context.Background(), 700*time.Millisecond)
		defer cancel()
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, apiA.URL+"/f/"+feed, nil)
		req.Header.Set(queueSecretHeader, secret)
		req.Header.Set("X-Forwarded-For", clientIP)
		req.Header.Set("X-Real-IP", clientIP)
		req.Header.Set("User-Agent", agent)
		req.Header.Set("Accept", accept)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		raw, _ := io.ReadAll(resp.Body) // a stream ends at the context deadline
		return raw
	}
	if body := get("application/json"); !bytes.Contains(body, []byte(postMarker)) {
		t.Fatalf("plain read = %s", body)
	}
	if body := get("text/event-stream"); !bytes.Contains(body, []byte(postMarker)) {
		t.Fatalf("stream = %s", body)
	}
	rig.post(t, owner, feed, postMarker+"-2")

	// A post is never forwarded: B stores nothing, in either store.
	time.Sleep(700 * time.Millisecond)
	if n := msB.Count(); n != 0 {
		t.Errorf("node B stored %d messages from a feed", n)
	}
	if n := envB.CountDurable() + envB.CountEphemeral(); n != 0 {
		t.Errorf("node B stored %d envelopes from a feed", n)
	}
	if n := envA.CountDurable() + envA.CountEphemeral(); n != 0 {
		t.Errorf("node A published %d envelopes for a feed", n)
	}

	// Positive control: a real forward from A shows in the capture.
	controlMarker := "feed-privacy-control-" + feed[:8]
	_, recipientHex, _ := newKeyWallet(t)
	_, otherSenderHex, _ := newKeyWallet(t)
	control := &messaging.Message{
		Sender: otherSenderHex, Recipient: recipientHex, MessageBox: "control", Body: controlMarker,
		MessageID: "control-" + feed[:8], Timestamp: time.Now().Unix(),
	}
	if sent := mgrA.ForwardMessage(control); sent < 1 {
		t.Fatalf("control forward reached %d peers", sent)
	}
	waitForQueueCondition(t, func() bool { return bytes.Contains(mesh.View(), []byte(controlMarker)) }, "the control forward in the capture")

	closeAll()

	needles := map[string][]byte{
		"post text": []byte(postMarker), "feed id": []byte(feed), "secret": []byte(secret),
		"member id": []byte(member),
	}
	privateToNodeA := map[string][]byte{
		"client address": []byte(clientIP), "user agent": []byte(agent), "secret": []byte(secret),
	}
	captured := map[string][]byte{"log": logs.Bytes(), "mesh": mesh.View()}
	for where, data := range captured {
		for name, needle := range needles {
			if where == "log" && name != "secret" && name != "post text" {
				continue
			}
			if bytes.Contains(data, needle) {
				t.Errorf("%s capture holds the %s", where, name)
			}
		}
		for name, needle := range privateToNodeA {
			if bytes.Contains(data, needle) {
				t.Errorf("%s capture holds the %s", where, name)
			}
		}
	}
	for _, kv := range dumpLevelDBs(t, rootB) {
		for name, needle := range needles {
			if bytes.Contains(kv[0], needle) || bytes.Contains(kv[1], needle) {
				t.Errorf("node B database holds the %s under key %q", name, kv[0])
			}
		}
	}
	for _, kv := range dumpLevelDBs(t, rootA) {
		for name, needle := range privateToNodeA {
			if bytes.Contains(kv[0], needle) || bytes.Contains(kv[1], needle) {
				t.Errorf("node A database holds the %s under key %q", name, kv[0])
			}
		}
		if bytes.Contains(kv[0], []byte(ownerHex+"/"+member)) {
			t.Errorf("a key joins the owner to a member: %q", kv[0])
		}
	}
}
