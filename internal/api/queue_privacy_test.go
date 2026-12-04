package api

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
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
	"github.com/bsv-blockchain/go-sdk/message"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	sdkwallet "github.com/bsv-blockchain/go-sdk/wallet"
)

// TestQueueSendLeavesNoSenderIdentityAcrossTwoNodes is the CB acceptance
// test: a queue send on node A, meshed with node B through a byte-capturing
// proxy, leaves no sender identity in any database key or value on either
// node, in any captured log line, or in any mesh frame.
func TestQueueSendLeavesNoSenderIdentityAcrossTwoNodes(t *testing.T) {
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

	// Node A: API, messagebox, queues and mesh.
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

	// Node B dials A through a proxy that records both directions; the
	// capture view unmasks frames and decodes BRC-31 payloads.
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

	// The owner makes a secure-on-first-use queue on A.
	_, _, owner := newKeyWallet(t)
	out, code := authPost(t, owner, apiA.URL+"/queues/create", map[string]any{"secure_first_use": true})
	queue, _ := out["queue"].(map[string]any)
	id, _ := queue["id"].(string)
	secret, _ := out["secret"].(string)
	if code != http.StatusOK || id == "" || secret == "" {
		t.Fatalf("create = %d %v", code, out)
	}

	// An anonymous sender with a signing key, identity-looking headers, a
	// forwarded client address and a marked user agent.
	sender, _ := ec.NewPrivateKey()
	senderRaw := sender.PubKey().Compressed()
	senderHex := hex.EncodeToString(senderRaw)
	const clientIP = "203.0.113.77"
	const agent = "queue-privacy-agent-7f3a"
	bodyMarker := "queue-privacy-body-" + id[:8]
	for i := 0; i < 2; i++ {
		body := bodyMarker + "-" + strconv.Itoa(i)
		unix := strconv.FormatInt(time.Now().Unix(), 10)
		sig, err := message.Sign(capbox.SignedPreimage(id, unix, []byte(body)), sender, nil)
		open(err)
		answer := sendQueueRequest(t, apiA.URL, id, secret, body, map[string]string{
			queueSignatureHeader: hex.EncodeToString(sig), queueTimeHeader: unix,
			"X-BSV-Auth-Identity-Key": senderHex, "X-Bsv-Sender": senderHex, "X-Anvil-Sender": senderHex,
			"X-Forwarded-For": clientIP, "X-Real-IP": clientIP, "User-Agent": agent,
		})
		if answer.code != http.StatusOK {
			t.Fatalf("send %d = %d %s", i, answer.code, answer.body)
		}
	}
	out, code = authPost(t, owner, apiA.URL+"/listMessages", map[string]any{"messageBox": capbox.DefaultMessageBox})
	messages, _ := out["messages"].([]any)
	if code != http.StatusOK || len(messages) != 2 {
		t.Fatalf("owner list = %d %v", code, out)
	}
	for _, m := range messages {
		if m.(map[string]any)["sender"] != capbox.SenderPrefix+id {
			t.Fatalf("listed sender = %v", m)
		}
	}

	// Sends are never forwarded: B stores nothing.
	time.Sleep(700 * time.Millisecond)
	if n := msB.Count(); n != 0 {
		t.Errorf("node B stored %d messages from a queue send", n)
	}

	// Positive control: a real forward from A is visible in the capture,
	// so the capture would have seen a forwarded queue send.
	controlMarker := "queue-privacy-control-" + id[:8]
	_, recipientHex, _ := newKeyWallet(t)
	_, otherSenderHex, _ := newKeyWallet(t)
	control := &messaging.Message{
		Sender: otherSenderHex, Recipient: recipientHex, MessageBox: "control", Body: controlMarker,
		MessageID: "control-" + id[:8], Timestamp: time.Now().Unix(),
	}
	if sent := mgrA.ForwardMessage(control); sent < 1 {
		t.Fatalf("control forward reached %d peers", sent)
	}
	waitForQueueCondition(t, func() bool { return bytes.Contains(mesh.View(), []byte(controlMarker)) }, "the control forward in the capture")

	closeAll()

	legacyPreimage := append([]byte("anvil-queue-sofu/v1\n"+id+"\n"), senderRaw...)
	legacyBinding := sha256.Sum256(legacyPreimage)
	identityNeedles := map[string][]byte{
		"sender key hex":       []byte(senderHex),
		"sender key hex upper": []byte(strings.ToUpper(senderHex)),
		"sender key bytes":     senderRaw,
		"recomputable binding": []byte(hex.EncodeToString(legacyBinding[:])),
		"client address":       []byte(clientIP),
		"user agent":           []byte(agent),
		"secret":               []byte(secret),
	}
	for root, label := range map[string]string{rootA: "node A", rootB: "node B"} {
		for _, kv := range dumpLevelDBs(t, root) {
			for name, needle := range identityNeedles {
				if bytes.Contains(kv[0], needle) || bytes.Contains(kv[1], needle) {
					t.Errorf("%s database holds the %s under key %q", label, name, kv[0])
				}
			}
		}
	}
	for _, kv := range dumpLevelDBs(t, rootB) {
		if bytes.Contains(kv[0], []byte(id)) || bytes.Contains(kv[1], []byte(id)) || bytes.Contains(kv[1], []byte(bodyMarker)) {
			t.Errorf("node B database holds the queue send under key %q", kv[0])
		}
	}
	captured := map[string][]byte{"log": logs.Bytes(), "mesh": mesh.View()}
	for where, data := range captured {
		for name, needle := range identityNeedles {
			if bytes.Contains(data, needle) {
				t.Errorf("%s capture holds the %s", where, name)
			}
		}
		for name, needle := range map[string]string{"queue id": id, "body": bodyMarker, "queue sender": capbox.SenderPrefix} {
			if bytes.Contains(data, []byte(needle)) {
				t.Errorf("%s capture holds the %s", where, name)
			}
		}
	}
}
