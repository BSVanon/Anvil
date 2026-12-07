package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/envelope"
	"github.com/BSVanon/Anvil/internal/gossip"
	"github.com/BSVanon/Anvil/internal/messaging"
	"github.com/bsv-blockchain/go-sdk/auth"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	sdkwallet "github.com/bsv-blockchain/go-sdk/wallet"
)

type bridgeMember struct {
	peer       *auth.Peer
	remote     *ec.PublicKey
	privateKey *ec.PrivateKey
}

func connectBridgeMember(t *testing.T, node *bootNode, key *ec.PrivateKey) *bridgeMember {
	t.Helper()
	transport, err := gossip.NewWSTransportAdapter("ws://" + node.meshListen)
	if err != nil {
		t.Fatal(err)
	}
	peer := auth.NewPeer(&auth.PeerOptions{Wallet: sdkwallet.NewTestWallet(t, key), Transport: transport})
	peer.ListenForGeneralMessages(func(context.Context, *ec.PublicKey, []byte) error { return nil })
	if err := peer.Start(); err != nil {
		t.Fatal(err)
	}
	go transport.StartReceive()
	t.Cleanup(func() { _ = peer.Stop(); _ = transport.Close() })
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	session, err := peer.GetAuthenticatedSession(ctx, nil, 5000)
	if err != nil {
		t.Fatalf("closed member handshake: %v", err)
	}
	return &bridgeMember{peer: peer, remote: session.PeerIdentityKey, privateKey: key}
}

func (m *bridgeMember) send(t *testing.T, kind gossip.MessageType, payload any) {
	t.Helper()
	encoded, err := gossip.Encode(kind, payload)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if err := m.peer.ToPeer(ctx, encoded, m.remote, 5000); err != nil {
		t.Fatalf("closed member send %s: %v", kind, err)
	}
}

func (m *bridgeMember) sendApplicationState(t *testing.T, slashTarget, homeIdentity string) {
	t.Helper()
	sourceIdentity := fmt.Sprintf("%x", m.privateKey.PubKey().Compressed())
	recipientKey, _ := ec.NewPrivateKey()
	message := messaging.Message{
		MessageID: "bridge-closed-message", Sender: sourceIdentity,
		Recipient:  fmt.Sprintf("%x", recipientKey.PubKey().Compressed()),
		MessageBox: "bridge", Body: "closed-side", Timestamp: time.Now().Unix(),
	}
	canonical := message.MessageID + "\n" + message.Recipient + "\n" + message.MessageBox + "\n" + message.Body + "\n" + fmt.Sprintf("%d", message.Timestamp)
	digest := sha256.Sum256([]byte(canonical))
	signature, err := m.privateKey.Sign(digest[:])
	if err != nil {
		t.Fatal(err)
	}
	m.send(t, gossip.MsgForward, gossip.MsgForwardPayload{Message: message, Signature: hex.EncodeToString(signature.Serialize())})

	memberKey, _ := ec.NewPrivateKey()
	now := time.Now()
	record := messaging.PrivateHomeRecord{
		Kind: messaging.PrivateHomeClaim, Member: fmt.Sprintf("%x", memberKey.PubKey().Compressed()),
		Homes: []string{homeIdentity}, IssuedAt: now.UnixMilli(), ExpiresAt: now.Add(10 * time.Minute).Unix(),
	}
	wallet, err := sdkwallet.NewProtoWallet(sdkwallet.ProtoWalletArgs{Type: sdkwallet.ProtoWalletArgsTypePrivateKey, PrivateKey: memberKey})
	if err != nil {
		t.Fatal(err)
	}
	result, err := wallet.CreateSignature(t.Context(), sdkwallet.CreateSignatureArgs{
		EncryptionArgs: sdkwallet.EncryptionArgs{
			ProtocolID: sdkwallet.Protocol{SecurityLevel: sdkwallet.SecurityLevelEveryApp, Protocol: "anvil private home"},
			KeyID:      "1", Counterparty: sdkwallet.Counterparty{Type: sdkwallet.CounterpartyTypeAnyone},
		},
		Data: messaging.PrivateHomeCanonicalBytes(record),
	}, "")
	if err != nil {
		t.Fatal(err)
	}
	record.Signature = hex.EncodeToString(result.Signature.Serialize())
	m.send(t, gossip.MsgHomeClaim, gossip.HomeClaimPayload{Records: []messaging.PrivateHomeRecord{record}})
	m.send(t, gossip.MsgACMEChallenge, gossip.ACMEChallengePayload{
		Key: "bridge-token+http-01", Value: []byte("closed-side"), Expires: now.Add(5 * time.Minute).Unix(),
	})
	m.send(t, gossip.MsgSlashWarning, gossip.SlashWarningPayload{
		Target: slashTarget, Reporter: sourceIdentity, Reason: gossip.SlashGossipSpam,
		Evidence: "bridge", Timestamp: now.Unix(),
	})
}

func (m *bridgeMember) sendEnvelope(t *testing.T, topic, payload string) {
	t.Helper()
	env := &envelope.Envelope{Type: "data", Topic: topic, Payload: payload, TTL: 300, Timestamp: time.Now().Unix()}
	env.Sign(m.privateKey)
	raw, err := env.Marshal()
	if err != nil {
		t.Fatal(err)
	}
	m.send(t, gossip.MsgData, json.RawMessage(raw))
}

func bridgeACMEStateExists(node *bootNode) bool {
	entries, err := os.ReadDir(filepath.Join(node.dataDir, "acme"))
	return err == nil && len(entries) > 0
}

// bridgeApplicationCounts opens a stopped node's message and private-home
// stores with identical options, so the closed-side positive control and the
// public-side emptiness check read state through the same code path.
func bridgeApplicationCounts(t *testing.T, node *bootNode) (messages, homes int) {
	t.Helper()
	messageStore, err := messaging.NewStore(filepath.Join(node.dataDir, "messages"), messaging.Options{TTLSeconds: 3600})
	if err != nil {
		t.Fatal(err)
	}
	defer messageStore.Close()
	store := messaging.NewPrivateHomeStore(messageStore, messaging.PrivateHomeOptions{MaxMembers: 10, MaxTTL: 3600})
	return messageStore.Count(), store.Count()
}

func assertClosedApplicationStateCreated(t *testing.T, node *bootNode) {
	t.Helper()
	messages, homes := bridgeApplicationCounts(t, node)
	if messages == 0 {
		t.Fatal("closed-side peer received no message; source path did not run")
	}
	if homes == 0 {
		t.Fatal("closed-side peer received no private-home record; source path did not run")
	}
}

// assertClosedSideSlashRan proves a slash warning reached the closed side,
// so the public node's lack of one is meaningful.
func assertClosedSideSlashRan(t *testing.T, closed *bootNode) {
	t.Helper()
	if !strings.Contains(closed.output.String(), "slash warning received") {
		t.Fatal("closed-side node never handled the slash warning; source path did not run")
	}
}

func setOrInsertConfigValue(t *testing.T, config, section, key, value string) string {
	t.Helper()
	lines := strings.Split(config, "\n")
	inSection := false
	sectionFound := false
	for i, line := range lines {
		if strings.HasPrefix(line, "[") && strings.HasSuffix(line, "]") {
			if inSection {
				lines = append(lines, "")
				copy(lines[i+1:], lines[i:])
				lines[i] = key + " = " + value
				return strings.Join(lines, "\n")
			}
			inSection = line == "["+section+"]"
			sectionFound = sectionFound || inSection
			continue
		}
		if inSection && strings.HasPrefix(strings.TrimSpace(line), key+" =") {
			lines[i] = key + " = " + value
			return strings.Join(lines, "\n")
		}
	}
	if !sectionFound {
		t.Fatalf("missing [%s]", section)
	}
	return strings.Join(append(lines, key+" = "+value), "\n")
}

func TestSetOrInsertConfigValue(t *testing.T) {
	withoutKey := "[messaging]\nttl_seconds = 3600\n[mesh]\nunlisted = false\n"
	inserted := setOrInsertConfigValue(t, withoutKey, "messaging", "private_homes", "true")
	if !strings.Contains(inserted, "[messaging]\nttl_seconds = 3600\nprivate_homes = true\n[mesh]") {
		t.Fatalf("value was not inserted in [messaging]:\n%s", inserted)
	}
	updated := setOrInsertConfigValue(t, inserted, "messaging", "private_homes", "false")
	if strings.Count(updated, "private_homes =") != 1 || !strings.Contains(updated, "private_homes = false") {
		t.Fatalf("existing value was not replaced exactly once:\n%s", updated)
	}
}
