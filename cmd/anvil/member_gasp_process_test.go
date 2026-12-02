package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/api"
	"github.com/BSVanon/Anvil/internal/headers"
	anviloverlay "github.com/BSVanon/Anvil/internal/overlay"
	"github.com/BSVanon/Anvil/internal/overlay/overlaytest"
	"github.com/BSVanon/Anvil/internal/overlay/provenance"
	anvilstorage "github.com/BSVanon/Anvil/internal/overlay/storage"
	"github.com/BSVanon/Anvil/internal/overlay/v3engine"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/bsv-blockchain/go-sdk/transaction"
	sdkwallet "github.com/bsv-blockchain/go-sdk/wallet"
)

const memberProcessEnv = "ANVIL_MD2_MEMBER_PROCESS"

type memberProcessNode struct {
	cmd    *exec.Cmd
	url    string
	stderr bytes.Buffer
}

func startMemberProcessNode(t *testing.T, root, wif string, allowed []string) *memberProcessNode {
	t.Helper()
	encoded, err := json.Marshal(allowed)
	if err != nil {
		t.Fatal(err)
	}
	node := &memberProcessNode{}
	node.cmd = exec.Command(os.Args[0], "-test.run=^TestMemberGASPProcessNode$")
	node.cmd.Env = append(os.Environ(), memberProcessEnv+"=1", "ANVIL_MD2_ROOT="+root, "ANVIL_MD2_WIF="+wif, "ANVIL_MD2_ALLOWED="+string(encoded))
	stdout, err := node.cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	node.cmd.Stderr = &node.stderr
	if err := node.cmd.Start(); err != nil {
		t.Fatal(err)
	}
	reader := bufio.NewReader(stdout)
	line, err := reader.ReadString('\n')
	if err != nil || !strings.HasPrefix(line, "READY ") {
		_ = node.cmd.Wait()
		remainder, _ := io.ReadAll(reader)
		t.Fatalf("member node did not become ready: output=%q err=%v stderr=%s", line+string(remainder), err, node.stderr.String())
	}
	node.url = strings.TrimSpace(strings.TrimPrefix(line, "READY "))
	t.Cleanup(func() {
		if node.cmd.Process != nil {
			_ = node.cmd.Process.Kill()
		}
		_ = node.cmd.Wait()
	})
	return node
}

func TestMemberGASPThreeNodeProcessAcceptance(t *testing.T) {
	keys := make([]*ec.PrivateKey, 3)
	identities := make([]string, 3)
	for i := range keys {
		var err error
		keys[i], err = ec.NewPrivateKey()
		if err != nil {
			t.Fatal(err)
		}
		identities[i] = hex.EncodeToString(keys[i].PubKey().Compressed())
	}
	nodes := make([]*memberProcessNode, 3)
	for i := range nodes {
		allowed := []string{identities[(i+1)%3], identities[(i+2)%3]}
		nodes[i] = startMemberProcessNode(t, filepath.Join(t.TempDir(), fmt.Sprintf("node-%d", i)), keys[i].Wif(), allowed)
	}
	for i, node := range nodes {
		peers := []string{nodes[(i+1)%3].url, nodes[(i+2)%3].url}
		memberProcessPost(t, node.url+"/test/peers", peers, nil)
	}

	memberProcessPost(t, nodes[2].url+"/test/seed", nil, nil)
	memberProcessPost(t, nodes[0].url+"/test/sync", map[string]string{"peer": nodes[2].url}, nil)
	memberProcessAssertHeld(t, nodes[0].url)
	memberProcessPost(t, nodes[1].url+"/test/sync", map[string]string{"peer": nodes[0].url}, nil)
	memberProcessAssertHeld(t, nodes[1].url)

	request, err := http.NewRequest(http.MethodPost, nodes[0].url+"/requestSyncResponse", strings.NewReader(`{"version":1,"since":0,"limit":10}`))
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("X-BSV-Topic", memberSyncTestTopic)
	response, err := (&http.Client{Timeout: 5 * time.Second}).Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	var public struct {
		Outputs []any `json:"UTXOList"`
	}
	if err := json.NewDecoder(response.Body).Decode(&public); err != nil {
		t.Fatal(err)
	}
	if response.StatusCode != http.StatusOK || len(public.Outputs) != 0 {
		t.Fatalf("A public GASP response = status %d outputs %d, want 200/0", response.StatusCode, len(public.Outputs))
	}
}

func memberProcessPost(t *testing.T, url string, payload any, out any) {
	t.Helper()
	body, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	response, err := (&http.Client{Timeout: 15 * time.Second}).Post(url, "application/json", bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	raw, _ := io.ReadAll(response.Body)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("POST %s = %d: %s", url, response.StatusCode, raw)
	}
	if out != nil {
		if err := json.Unmarshal(raw, out); err != nil {
			t.Fatal(err)
		}
	}
}

func memberProcessAssertHeld(t *testing.T, base string) {
	t.Helper()
	var answer struct {
		Held bool `json:"held"`
	}
	memberProcessPost(t, base+"/test/has", nil, &answer)
	if !answer.Held {
		t.Fatalf("%s does not hold the synced output", base)
	}
}

func TestMemberGASPProcessNode(t *testing.T) {
	if os.Getenv(memberProcessEnv) != "1" {
		return
	}
	root := os.Getenv("ANVIL_MD2_ROOT")
	key, err := ec.PrivateKeyFromWif(os.Getenv("ANVIL_MD2_WIF"))
	if err != nil {
		t.Fatal(err)
	}
	wallet, err := sdkwallet.NewCompletedProtoWallet(key)
	if err != nil {
		t.Fatal(err)
	}
	var allowed []string
	if err := json.Unmarshal([]byte(os.Getenv("ANVIL_MD2_ALLOWED")), &allowed); err != nil {
		t.Fatal(err)
	}
	eng, store, closeNode := newMemberProcessEngine(t, root)
	defer closeNode()
	handlers := v3engine.NewHandlers(eng)
	srv := api.NewServer(api.ServerConfig{
		Wallet: wallet, IdentityPub: hex.EncodeToString(key.PubKey().Compressed()),
		MemberGASP: api.MemberGASPConfig{
			SyncResponse: http.HandlerFunc(handlers.MemberRequestSyncResponse),
			ForeignNode:  http.HandlerFunc(handlers.MemberRequestForeignGASPNode),
			AllowedPeers: allowed,
		},
	})
	defer srv.Close()
	handlers.Register(srv.Mux(), srv.CorsWrap)
	registerMemberProcessControls(t, srv.Mux(), eng, store, wallet)
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	fmt.Printf("READY http://%s\n", listener.Addr().String())
	server := &http.Server{Handler: srv.Handler(), ReadHeaderTimeout: 5 * time.Second}
	if err := server.Serve(listener); err != nil && err != http.ErrServerClosed {
		t.Fatal(err)
	}
}

func newMemberProcessEngine(t *testing.T, root string) (*engine.Engine, *anvilstorage.Storage, func()) {
	t.Helper()
	directory, err := anviloverlay.NewDirectory(filepath.Join(root, "overlay"))
	if err != nil {
		t.Fatal(err)
	}
	store := anvilstorage.New(directory.DB())
	if err := store.InitializeProvenance(context.Background(), true); err != nil {
		t.Fatal(err)
	}
	headerStore, err := headers.NewTestStore(filepath.Join(root, "headers"))
	if err != nil {
		t.Fatal(err)
	}
	overlaytest.SeedFundingBlock(t, headerStore)
	eng := engine.NewEngine(&engine.Config{
		Storage: store, ChainTracker: headerStore,
		Managers: map[string]engine.TopicManager{memberSyncTestTopic: memberSyncTestManager{}},
	})
	eng.SyncConfiguration = buildSyncConfiguration(eng, []string{"named"})
	return eng, store, func() { _ = headerStore.Close(); _ = directory.Close() }
}

func registerMemberProcessControls(t *testing.T, mux *http.ServeMux, eng *engine.Engine, store *anvilstorage.Storage, wallet sdkwallet.Interface) {
	t.Helper()
	var peerMu sync.RWMutex
	named := make(map[string]struct{})
	mux.HandleFunc("POST /test/peers", func(w http.ResponseWriter, r *http.Request) {
		var peers []string
		if err := json.NewDecoder(r.Body).Decode(&peers); err != nil {
			http.Error(w, "bad peers", http.StatusBadRequest)
			return
		}
		peerMu.Lock()
		named = make(map[string]struct{}, len(peers))
		for _, peer := range peers {
			named[peer] = struct{}{}
		}
		peerMu.Unlock()
		writeProcessJSON(w, map[string]bool{"ok": true})
	})
	mux.HandleFunc("POST /test/seed", func(w http.ResponseWriter, _ *http.Request) {
		tagged, _ := memberSyncTaggedBEEF(t)
		_, err := eng.Submit(provenance.WithIngress(context.Background(), provenance.IngressPublic), tagged, engine.SubmitModeHistorical, nil)
		if err != nil {
			http.Error(w, "seed failed", http.StatusInternalServerError)
			return
		}
		writeProcessJSON(w, map[string]bool{"ok": true})
	})
	mux.HandleFunc("POST /test/sync", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Peer string `json:"peer"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			http.Error(w, "bad peer", http.StatusBadRequest)
			return
		}
		peerMu.RLock()
		_, listed := named[body.Peer]
		peerMu.RUnlock()
		if !listed {
			http.Error(w, "peer not named", http.StatusForbidden)
			return
		}
		err := syncNamedPeer(r.Context(), eng, memberSyncTestTopic, body.Peer, 1, newBRC31HTTPClient(wallet, slog.Default()), http.DefaultClient, slog.Default(), nil)
		if err != nil {
			http.Error(w, "sync failed", http.StatusBadGateway)
			return
		}
		writeProcessJSON(w, map[string]bool{"ok": true})
	})
	mux.HandleFunc("POST /test/has", func(w http.ResponseWriter, _ *http.Request) {
		topic := memberSyncTestTopic
		outpoint := &transaction.Outpoint{Txid: *overlaytest.FundingTx().TxID(), Index: 0}
		_, err := store.FindOutput(context.Background(), outpoint, &topic, nil, false)
		writeProcessJSON(w, map[string]bool{"held": err == nil})
	})
}

func writeProcessJSON(w http.ResponseWriter, value any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(value)
}
