package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/envelope"
	"github.com/BSVanon/Anvil/internal/gossip"
	"github.com/BSVanon/Anvil/internal/logaddr"
	"github.com/BSVanon/Anvil/internal/nodepost"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/bsv-blockchain/go-sdk/wallet"
	"github.com/stretchr/testify/require"
)

func configureReviewBootNode(t *testing.T, node *bootNode, update func(string) string) {
	t.Helper()
	raw, err := os.ReadFile(node.configPath)
	if err != nil {
		t.Fatal(err)
	}
	cfg := replaceMeshSeeds(t, string(raw), "ws://127.0.0.1:1")
	cfg = setOrInsertConfigValue(t, cfg, "bsv", "nodes", `["127.0.0.1:1"]`)
	cfg = setOrInsertConfigValue(t, cfg, "bsv", "default_seeds", "false")
	cfg = setOrInsertConfigValue(t, cfg, "bsv", "header_fallback_disabled", "true")
	cfg = replaceConfigValue(t, cfg, "upgrade", "discovery", `"chain"`)
	if err := os.WriteFile(node.configPath, []byte(update(cfg)), 0600); err != nil {
		t.Fatal(err)
	}
}

func TestLogLeakFatalListeners(t *testing.T) {
	for _, tc := range []struct{ name, want string }{
		{"REST bind", "REST API listener failed. Check node.api_listen"},
		{"REST TLS", "REST API TLS listener failed. Check node.api_listen, api.tls_cert and api.tls_key"},
		{"mesh bind", "mesh listener failed. Check node.listen"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			node := newBootNode(t, "fatal", "")
			var forbidden string
			configureReviewBootNode(t, node, func(cfg string) string {
				if tc.name == "REST TLS" {
					forbidden = filepath.Join(t.TempDir(), "missing-review-cert.pem")
					cfg = replaceConfigValue(t, cfg, "node", "listen", `""`)
					cfg = replaceConfigValue(t, cfg, "api", "tls_cert", fmt.Sprintf("%q", forbidden))
					return replaceConfigValue(t, cfg, "api", "tls_key", fmt.Sprintf("%q", forbidden))
				}
				listener, err := net.Listen("tcp", "127.0.0.1:18443")
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = listener.Close() })
				forbidden = listener.Addr().String()
				key := "api_listen"
				if tc.name == "mesh bind" {
					key = "listen"
				}
				return replaceConfigValue(t, cfg, "node", key, fmt.Sprintf("%q", forbidden))
			})
			ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^$")
			cmd.Env = append(environmentWithout("ANVIL_TEST_RUN_MAIN", "ANVIL_TEST_CONFIG", "ANVIL_IDENTITY_WIF"),
				"ANVIL_TEST_RUN_MAIN=1", "ANVIL_TEST_CONFIG="+node.configPath, "ANVIL_IDENTITY_WIF="+node.wif)
			out, err := cmd.CombinedOutput()
			var exit *exec.ExitError
			if !errors.As(err, &exit) || exit.ExitCode() != 1 {
				t.Fatalf("expected fatal exit 1, got %v\n%s", err, out)
			}
			var fatalLine string
			for _, line := range strings.Split(string(out), "\n") {
				if strings.Contains(line, "level=ERROR") && (strings.Contains(line, "listener") || strings.Contains(line, "api server")) {
					fatalLine = line
				}
			}
			if strings.Contains(string(out), forbidden) || !strings.Contains(fatalLine, tc.want) || !strings.Contains(fatalLine, "error_class=") {
				t.Fatalf("unexpected fatal listener diagnostic %q\n%s", fatalLine, out)
			}
		})
	}
}

func TestLogLeakNamedPeerFallback(t *testing.T) {
	prev := logaddr.Current()
	logaddr.SetMode(logaddr.Full)
	t.Cleanup(func() { logaddr.SetMode(prev) })
	eng, _ := newMemberSyncEngine(t, true)
	auth := &statusSyncClient{status: http.StatusNotFound}
	var options, canonical int
	plain := syncHandlerClient{handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodOptions && r.URL.Path == "/private-path/member/requestSyncResponse" {
			options++
			w.WriteHeader(http.StatusNotFound)
			return
		}
		if r.URL.Path == "/private-path/requestSyncResponse" {
			canonical++
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"UTXOList":[],"since":0}`))
			return
		}
		t.Errorf("unexpected fallback request %s %s", r.Method, r.URL.Path)
		w.WriteHeader(http.StatusBadRequest)
	})}
	var logs bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logs, nil))
	peer := "https://fallback-user-sentinel@peer.example:8443/private-path"
	if err := syncNamedPeer(t.Context(), eng, memberSyncTestTopic, peer, 1, auth, plain, logger, nil); err != nil {
		t.Fatal(err)
	}
	if options != 1 || canonical != 1 || !auth.saw("/private-path/member/requestSyncResponse") {
		t.Fatalf("member, OPTIONS and canonical requests did not run, options=%d canonical=%d", options, canonical)
	}
	got := logs.String()
	require.Contains(t, got, "code=GASP_MEMBER_ROUTE_NOT_FOUND peer=peer.example:8443")
	for _, forbidden := range []string{"https://", "fallback-user-sentinel", "private-path"} {
		require.NotContains(t, got, forbidden)
	}
}

func TestLogLeakNamedPeerRefusal(t *testing.T) {
	prev := logaddr.Current()
	logaddr.SetMode(logaddr.Prefix)
	t.Cleanup(func() { logaddr.SetMode(prev) })
	eng, _ := newMemberSyncEngine(t, true)
	auth := &statusSyncClient{status: http.StatusForbidden}
	plain := &statusSyncClient{status: http.StatusNoContent}
	var logs bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logs, nil))
	const peer = "https://refused-user-sentinel@198.51.100.17:9443/private"
	err := syncNamedPeer(t.Context(), eng, memberSyncTestTopic, peer, 1, auth, plain, logger, nil)
	if err == nil || err.Error() != memberGASPForbiddenCode || auth.calls() != 1 || plain.calls() != 0 {
		t.Fatalf("member refusal: err=%v, member calls=%d, fallback calls=%d", err, auth.calls(), plain.calls())
	}
	if got := logs.String(); !strings.Contains(got, "code="+memberGASPForbiddenCode+" peer=198.51.100.0/24") ||
		!strings.Contains(got, "topic="+memberSyncTestTopic) || strings.Contains(got, "198.51.100.17") ||
		strings.Contains(got, "https://") || strings.Contains(got, "refused-user-sentinel") || strings.Contains(got, "/private") {
		t.Errorf("unexpected member refusal diagnostic: %s", got)
	}
}

func TestLogLeakFirstAdmittedMeshEnvelope(t *testing.T) {
	node := newBootNode(t, "envelope", "")
	configureReviewBootNode(t, node, func(cfg string) string { return cfg })
	node.start(t)
	node.waitForReady(t)
	key, err := ec.NewPrivateKey()
	if err != nil {
		t.Fatal(err)
	}
	sender := gossip.NewManager(gossip.ManagerConfig{
		Wallet: wallet.NewTestWallet(t, key), Store: mustEnvelopeStore(t), IdentityKey: key,
	})
	t.Cleanup(sender.Stop)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	if err := sender.ConnectPeer(ctx, "ws://"+node.meshListen); err != nil {
		t.Fatal(err)
	}
	require.Eventually(t, func() bool {
		return slices.Contains(sender.Interests()[node.identity], "")
	}, 5*time.Second, 10*time.Millisecond, "daemon did not advertise its mesh interests")
	env := &envelope.Envelope{Type: "data", Topic: "review-sentinel", Payload: "fixture", TTL: 300, Timestamp: time.Now().Unix()}
	env.Sign(key)
	sender.BroadcastEnvelope(env)
	line := node.output.waitForReviewLine(ctx, "mesh: receiving live data from peers")
	if line == "" || strings.Contains(line, env.Topic) || strings.Contains(line, env.Pubkey[:16]) {
		t.Fatalf("unexpected envelope diagnostic %q\n%s", line, node.lastLines())
	}
}

func (b *lockedBuffer) waitForReviewLine(ctx context.Context, marker string) string {
	tick := time.NewTicker(10 * time.Millisecond)
	defer tick.Stop()
	for {
		for _, line := range strings.Split(b.String(), "\n") {
			if strings.Contains(line, marker) {
				return line
			}
		}
		select {
		case <-ctx.Done():
			return ""
		case <-tick.C:
		}
	}
}

func TestLogLeakExpiredPublication(t *testing.T) {
	var logs bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logs, nil))
	delivery := advertJournalDelivery(nil, nil, nil, logger)
	txid := strings.Repeat("ab", 32)
	tracker := nodepost.Tracker{Topics: []string{"review-sentinel"}}
	for _, entry := range []nodepost.Entry{
		{Outcome: txid},
		{Original: nodepost.Candidate{TxID: txid}},
	} {
		delivery.Expired(entry, tracker)
	}
	if got := logs.String(); strings.Contains(got, txid) || strings.Contains(got, tracker.Topics[0]) ||
		strings.Count(got, "topics=1") != 2 {
		t.Fatalf("unexpected expiry diagnostics %s", got)
	}
}
