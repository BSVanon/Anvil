package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/envelope"
	"github.com/BSVanon/Anvil/internal/gossip"
	"github.com/bsv-blockchain/go-sdk/auth"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	sdkwallet "github.com/bsv-blockchain/go-sdk/wallet"
)

const bridgeAuthToken = "bridge-test-token"

func TestBridgePeerClassProcesses(t *testing.T) {
	if testing.Short() {
		t.Skip("starts four node subprocesses")
	}
	a := newBootNode(t, "member-a", "")
	b := newBootNode(t, "member-b", "")
	g := newBootNode(t, "gateway", "")
	p := newBootNode(t, "public", "")
	gatewayHTTPSListen := freeLoopbackAddress(t)
	gatewayHTTPListen := freeLoopbackAddress(t)
	memberSourceKey, _ := ec.NewPrivateKey()
	memberSourceIdentity := fmt.Sprintf("%x", memberSourceKey.PubKey().Compressed())
	hostileKey, _ := ec.NewPrivateKey()
	hostileIdentity := fmt.Sprintf("%x", hostileKey.PubKey().Compressed())

	a.rewriteConfig(t, func(config string) string {
		config = insertMeshValues(t, config, []string{allowedPeersLine(g.identity)})
		return setOrInsertConfigValue(t, config, "messaging", "private_homes", "true")
	})
	b.rewriteConfig(t, func(config string) string {
		config = insertMeshValues(t, config, []string{allowedPeersLine(g.identity)})
		return setOrInsertConfigValue(t, config, "messaging", "private_homes", "true")
	})
	g.rewriteConfig(t, func(config string) string {
		config = replaceConfigValue(t, config, "mesh", "unlisted", "true")
		config = replaceMeshSeedList(t, config, "ws://"+a.meshListen, "ws://"+b.meshListen)
		config = insertMeshValues(t, config, []string{allowedPeersLine(a.identity, b.identity, g.identity, memberSourceIdentity)})
		config = setOrInsertConfigValue(t, config, "messaging", "private_homes", "true")
		config = replaceConfigValue(t, config, "gateway", "enabled", "true")
		config = setOrInsertConfigValue(t, config, "gateway", "api_host", `"gateway.test"`)
		config = setOrInsertConfigValue(t, config, "gateway", "https_listen", fmt.Sprintf("%q", gatewayHTTPSListen))
		config = setOrInsertConfigValue(t, config, "gateway", "http_listen", fmt.Sprintf("%q", gatewayHTTPListen))
		config = setOrInsertConfigValue(t, config, "gateway", "acme_accept_tos", "false")
		return config + fmt.Sprintf(`

[[mesh.classes]]
name = "feed"
peers = [%q, %q]
receive_topics = ["bridge:on"]
rate_per_sec = 5
rate_burst = 50
`, p.identity, hostileIdentity)
	})
	p.rewriteConfig(t, func(config string) string {
		config = replaceMeshSeedList(t, config, "ws://"+g.meshListen)
		p.authToken = bridgeAuthToken
		return setOrInsertConfigValue(t, config, "api", "auth_token", `"`+bridgeAuthToken+`"`)
	})

	for _, node := range []*bootNode{a, b, g, p} {
		node.start(t)
		node.waitForReady(t)
	}
	waitForBridge(t, 30*time.Second, func() bool {
		return a.meshPeers() == 1 && b.meshPeers() == 1 && g.meshPeers() == 3 && p.meshPeers() == 1
	}, a, b, g, p)
	// PeerCount is updated at admission just before the interest frame is
	// handled, and no API shows whether it has been, so a fixed wait only
	// guesses: an envelope published before a node's interest frame is
	// handled is not forwarded to it, and never is again. Publish probes on a
	// topic the class accepts until the public node's probe reaches every
	// member, which can only happen over interests already in place; the
	// probes are on their own topic, so the counts below do not see them.
	probes := 0
	waitForBridge(t, 30*time.Second, func() bool {
		probes++
		postBridgeEnvelope(t, p, "bridge:on:ready", fmt.Sprintf(`{"probe":%d}`, probes))
		return nodeTopicCount(a, "bridge:on:ready") > 0 && nodeTopicCount(b, "bridge:on:ready") > 0 && nodeTopicCount(g, "bridge:on:ready") > 0
	}, a, b, g, p)

	postBridgeEnvelope(t, p, "bridge:on:item", `{"kind":"accepted"}`)
	sendHostileClassEnvelopes(t, g, hostileKey,
		struct{ topic, payload string }{"bridge:off:item", `{"kind":"dropped"}`},
		struct{ topic, payload string }{"bridge:on:hostile", `{"kind":"barrier"}`},
	)
	waitForBridge(t, 15*time.Second, func() bool {
		return nodeTopicCount(a, "bridge:on:item") == 1 &&
			nodeTopicCount(b, "bridge:on:item") == 1 && nodeTopicCount(g, "bridge:on:item") == 1 &&
			nodeTopicCount(g, "bridge:on:hostile") == 1
	}, a, b, g, p)
	if count := nodeTopicCount(g, "bridge:off:item"); count != 0 {
		t.Fatalf("gateway ingested %d off-topic class envelopes", count)
	}

	memberSource := connectBridgeMember(t, g, memberSourceKey)
	memberSource.sendApplicationState(t, a.identity, g.identity)
	memberSource.sendEnvelope(t, "bridge:on:state-barrier", `{"kind":"closed-state-created"}`)
	waitForBridge(t, 15*time.Second, func() bool {
		return nodeTopicCount(b, "bridge:on:state-barrier") == 1 &&
			strings.Contains(g.output.String(), "slash warning received") && bridgeACMEStateExists(g)
	}, a, b, g, p)

	assertPublicNodeReceivedNothing(t, p, a.identity, b.identity, g.identity, memberSourceIdentity)
	assertNodeDoesNotListIdentity(t, p, "/mesh/nodes", g.identity)
	assertNodeDoesNotListIdentity(t, p, "/mesh/status", g.identity)
	assertCountsOnly(t, g, "/mesh/nodes", "nodes")
	assertCountsOnly(t, g, "/mesh/status", "peer_list")
	assertCountsOnly(t, g, "/stats", "peer_list")
	assertCountsOnly(t, g, "/status", "recent_connections")
	b.stop(t)
	assertClosedApplicationStateCreated(t, b)
	assertClosedSideSlashRan(t, g)
	assertPublicApplicationStateEmpty(t, p)
}

func sendHostileClassEnvelopes(t *testing.T, node *bootNode, key *ec.PrivateKey, messages ...struct{ topic, payload string }) {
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
		t.Fatalf("hostile class handshake: %v", err)
	}
	for i, message := range messages {
		env := &envelope.Envelope{Type: "data", Topic: message.topic, Payload: message.payload, TTL: 300, Timestamp: time.Now().Unix() + int64(i)}
		env.Sign(key)
		raw, marshalErr := env.Marshal()
		if marshalErr != nil {
			t.Fatal(marshalErr)
		}
		payload, encodeErr := gossip.Encode(gossip.MsgData, json.RawMessage(raw))
		if encodeErr != nil {
			t.Fatal(encodeErr)
		}
		if err := peer.ToPeer(ctx, payload, session.PeerIdentityKey, 5000); err != nil {
			t.Fatalf("hostile class send %s: %v", message.topic, err)
		}
	}
}

func (n *bootNode) rewriteConfig(t *testing.T, rewrite func(string) string) {
	t.Helper()
	data, err := os.ReadFile(n.configPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(n.configPath, []byte(rewrite(string(data))), 0600); err != nil {
		t.Fatal(err)
	}
}

func allowedPeersLine(identities ...string) string {
	quoted := make([]string, len(identities))
	for i, identity := range identities {
		quoted[i] = fmt.Sprintf("%q", identity)
	}
	return "allowed_peers = [" + strings.Join(quoted, ", ") + "]"
}

func insertMeshValues(t *testing.T, config string, values []string) string {
	t.Helper()
	lines := strings.Split(config, "\n")
	for i, line := range lines {
		if strings.HasPrefix(strings.TrimSpace(line), "max_peers =") {
			insert := append([]string(nil), lines[:i+1]...)
			insert = append(insert, values...)
			lines = append(insert, lines[i+1:]...)
			return strings.Join(lines, "\n")
		}
	}
	t.Fatal("missing mesh insertion point")
	return ""
}

func insertAPIValue(t *testing.T, config, value string) string {
	t.Helper()
	marker := "[api]\n"
	if !strings.Contains(config, marker) {
		t.Fatal("missing [api]")
	}
	return strings.Replace(config, marker, marker+value+"\n", 1)
}

func replaceMeshSeedList(t *testing.T, config string, seeds ...string) string {
	t.Helper()
	lines := strings.Split(config, "\n")
	inMesh, inSeeds := false, false
	quoted := make([]string, len(seeds))
	for i, seed := range seeds {
		quoted[i] = fmt.Sprintf("%q", seed)
	}
	for i, line := range lines {
		if line == "[mesh]" {
			inMesh = true
			continue
		}
		if inMesh && strings.HasPrefix(strings.TrimSpace(line), "seeds = [") {
			lines[i] = "seeds = [" + strings.Join(quoted, ", ") + "]"
			inSeeds = true
			continue
		}
		if inSeeds {
			lines[i] = ""
			if strings.TrimSpace(line) == "]" {
				return strings.Join(lines, "\n")
			}
		}
	}
	t.Fatal("missing [mesh] seeds")
	return ""
}

func postBridgeEnvelope(t *testing.T, node *bootNode, topic, payload string) {
	t.Helper()
	key, err := ec.PrivateKeyFromWif(node.wif)
	if err != nil {
		t.Fatal(err)
	}
	env := &envelope.Envelope{Type: "data", Topic: topic, Payload: payload, TTL: 300, Timestamp: time.Now().Unix()}
	env.Sign(key)
	body, err := env.Marshal()
	if err != nil {
		t.Fatal(err)
	}
	request, err := http.NewRequest("POST", "http://"+node.apiListen+"/data", bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Authorization", "Bearer "+bridgeAuthToken)
	response, err := bootHTTPClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		data, _ := io.ReadAll(response.Body)
		t.Fatalf("publish %s: %s: %s", topic, response.Status, data)
	}
}

func nodeTopicCount(node *bootNode, topic string) int {
	response, err := bootHTTPClient.Get("http://" + node.apiListen + "/data?topic=" + url.QueryEscape(topic))
	if err != nil {
		return -1
	}
	defer response.Body.Close()
	var body struct {
		Count int `json:"count"`
	}
	if response.StatusCode != http.StatusOK || json.NewDecoder(response.Body).Decode(&body) != nil {
		return -1
	}
	return body.Count
}

func waitForBridge(t *testing.T, timeout time.Duration, ready func() bool, nodes ...*bootNode) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if ready() {
			return
		}
		for _, node := range nodes {
			if node.exited() {
				t.Fatalf("bridge node exited:\n%s", node.lastLines())
			}
		}
		time.Sleep(100 * time.Millisecond)
	}
	logs := make([]string, 0, len(nodes))
	for _, node := range nodes {
		logs = append(logs, node.lastLines())
	}
	t.Fatalf("bridge condition timed out:\n%s", strings.Join(logs, "\n---\n"))
}

func assertPublicNodeReceivedNothing(t *testing.T, public *bootNode, forbidden ...string) {
	t.Helper()
	response := getBridgeJSON(t, public, "/stats")
	envelopes, _ := response["envelopes"].(map[string]interface{})
	topics, _ := envelopes["topics"].(map[string]interface{})
	for topic := range topics {
		data := getBridgeJSON(t, public, "/data?topic="+url.QueryEscape(topic))
		items, _ := data["envelopes"].([]interface{})
		for _, item := range items {
			record, _ := item.(map[string]interface{})
			publisher, _ := record["pubkey"].(string)
			for _, identity := range forbidden {
				if publisher == identity {
					t.Fatalf("public node stored %s envelope from forbidden peer %s", topic, identity)
				}
			}
		}
	}
	lookup := getBridgeJSON(t, public, "/overlay/lookup?topic="+url.QueryEscape("anvil:mainnet"))
	peers, _ := lookup["peers"].([]interface{})
	for _, item := range peers {
		peer, _ := item.(map[string]interface{})
		identity, _ := peer["identity_pub"].(string)
		for _, forbiddenIdentity := range forbidden {
			if strings.EqualFold(identity, forbiddenIdentity) {
				t.Fatalf("public SHIP directory names forbidden identity %s: %+v", forbiddenIdentity, peer)
			}
		}
	}
	for _, identity := range forbidden {
		if strings.Contains(public.output.String(), "mesh envelope received") && strings.Contains(public.output.String(), identity[:16]) {
			t.Fatalf("public logs show an envelope item from %s:\n%s", identity, public.lastLines())
		}
	}
}

func assertPublicApplicationStateEmpty(t *testing.T, public *bootNode) {
	t.Helper()
	stats := getBridgeJSON(t, public, "/stats")
	if warnings, exists := stats["slash_warnings"]; exists {
		t.Fatalf("public node retained slash state: %+v", warnings)
	}
	public.stop(t)
	if messages, homes := bridgeApplicationCounts(t, public); messages != 0 || homes != 0 {
		t.Fatalf("public node retained %d relayed messages and %d private-home records", messages, homes)
	}
	if strings.Contains(public.output.String(), "slash warning received") {
		t.Fatalf("public node handled a closed-side slash warning:\n%s", public.lastLines())
	}
	if entries, readErr := os.ReadDir(filepath.Join(public.dataDir, "acme")); readErr == nil && len(entries) != 0 {
		t.Fatalf("public node retained ACME state: %d files", len(entries))
	} else if readErr != nil && !os.IsNotExist(readErr) {
		t.Fatal(readErr)
	}
}

func assertNodeDoesNotListIdentity(t *testing.T, node *bootNode, path, identity string) {
	t.Helper()
	body := getBridgeJSON(t, node, path)
	encoded, _ := json.Marshal(body)
	if bytes.Contains(encoded, []byte(identity)) {
		t.Fatalf("%s listed unlisted identity %s: %s", path, identity, encoded)
	}
}

func assertCountsOnly(t *testing.T, node *bootNode, path, forbiddenKey string) {
	t.Helper()
	body := getBridgeJSON(t, node, path)
	encoded, _ := json.Marshal(body)
	if bytes.Contains(encoded, []byte(`"`+forbiddenKey+`"`)) {
		t.Fatalf("%s exposed %s: %s", path, forbiddenKey, encoded)
	}
}

func getBridgeJSON(t *testing.T, node *bootNode, path string) map[string]interface{} {
	t.Helper()
	response, err := bootHTTPClient.Get("http://" + node.apiListen + path)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	var body map[string]interface{}
	if response.StatusCode != http.StatusOK || json.NewDecoder(response.Body).Decode(&body) != nil {
		t.Fatalf("GET %s failed: %s", path, response.Status)
	}
	return body
}
