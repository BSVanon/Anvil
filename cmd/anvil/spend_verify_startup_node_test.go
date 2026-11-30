package main

import (
	"context"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/api"
	"github.com/BSVanon/Anvil/internal/certgate"
	"github.com/BSVanon/Anvil/internal/config"
	"github.com/BSVanon/Anvil/internal/content"
	"github.com/BSVanon/Anvil/internal/headers"
	anvilmsg "github.com/BSVanon/Anvil/internal/messaging"
	"github.com/BSVanon/Anvil/internal/spendwatch"
	"github.com/BSVanon/Anvil/internal/spv"
	"github.com/BSVanon/Anvil/internal/txsource"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	sdkwallet "github.com/bsv-blockchain/go-sdk/wallet"
)

// startupNode is a node as it restarts: its config, loaded through
// config.Load; one private-home member admitted before the restart, bound
// to the case's revocation outpoint; and its message, header and proof
// stores, opened again. Every outside call it makes is refused and
// recorded (calls); the stub stands in for every provider.
type startupNode struct {
	cfg     *config.Config
	calls   *outsideCalls
	stub    *startupStub
	member  string
	store   *anvilmsg.Store
	headers *headers.Store
	proofs  *spv.ProofStore
}

func newStartupNode(t *testing.T, mode string, c startupCase) *startupNode {
	t.Helper()
	n := &startupNode{calls: guardOutsideCalls(t), stub: newStartupStub(t, c)}
	home, _ := ec.NewPrivateKey()
	homeHex := hex.EncodeToString(home.PubKey().Compressed())
	n.cfg = startupConfig(t, mode, c, n.stub, homeHex)
	n.member = persistAdmission(t, n.cfg, homeHex, c.outpoint.String())
	var err error
	if n.store, err = anvilmsg.NewStore(messageDir(n.cfg), anvilmsg.Options{TTLSeconds: n.cfg.Messaging.TTLSeconds}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = n.store.Close() })
	if n.headers, err = headers.NewTestStore(filepath.Join(n.cfg.Node.DataDir, "headers")); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = n.headers.Close() })
	if n.proofs, err = spv.NewProofStore(filepath.Join(n.cfg.Node.DataDir, "proofs")); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = n.proofs.Close() })
	return n
}

func messageDir(cfg *config.Config) string { return filepath.Join(cfg.Node.DataDir, "messages") }

// startupConfig loads, through config.Load, a node configured for private
// homes behind a certificate policy in mode, with c's transaction folder
// and the stub as every provider.
func startupConfig(t *testing.T, mode string, c startupCase, stub *startupStub, homeHex string) *config.Config {
	t.Helper()
	root := t.TempDir()
	folder := filepath.Join(root, "txs")
	if err := os.Mkdir(folder, 0o700); err != nil {
		t.Fatal(err)
	}
	for txid, raw := range c.folder {
		if err := os.WriteFile(filepath.Join(folder, txid+".tx"), raw, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	certifier, _ := ec.NewPrivateKey()
	typeBytes := make([]byte, 32)
	typeBytes[0] = 1
	toml := fmt.Sprintf(`[node]
name = "startup-order"
data_dir = %q

[mesh]
allowed_peers = [%q]

[messaging]
private_homes = true

[certgate]
certifiers = [%q]
types = [%q]
revocation_check = %q

[content]
tx_folder = %q

[providers]
whatsonchain_url = "%s/whatsonchain"
bananablocks_url = "%s/bananablocks"
bitails_url = "%s/bitails"
`, filepath.Join(root, "data"), homeHex, hex.EncodeToString(certifier.PubKey().Compressed()),
		base64.StdEncoding.EncodeToString(typeBytes), mode, folder, stub.srv.URL, stub.srv.URL, stub.srv.URL)
	path := filepath.Join(root, "anvil.toml")
	if err := os.WriteFile(path, []byte(toml), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}

// persistAdmission admits a new member's signed claim to homeHex, bound to
// outpoint, in the node's message store, which it then closes, as a node
// that has since restarted left it. It returns the member's identity.
func persistAdmission(t *testing.T, cfg *config.Config, homeHex, outpoint string) string {
	t.Helper()
	store, err := anvilmsg.NewStore(messageDir(cfg), anvilmsg.Options{TTLSeconds: cfg.Messaging.TTLSeconds})
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	member, _ := ec.NewPrivateKey()
	issuedAt := time.Now().UnixMilli()
	record := anvilmsg.PrivateHomeRecord{
		Kind: anvilmsg.PrivateHomeClaim, Member: hex.EncodeToString(member.PubKey().Compressed()), Homes: []string{homeHex},
		IssuedAt: issuedAt, ExpiresAt: issuedAt/1000 + 3600,
	}
	w, err := sdkwallet.NewProtoWallet(sdkwallet.ProtoWalletArgs{Type: sdkwallet.ProtoWalletArgsTypePrivateKey, PrivateKey: member})
	if err != nil {
		t.Fatal(err)
	}
	sig, err := w.CreateSignature(context.Background(), sdkwallet.CreateSignatureArgs{
		EncryptionArgs: sdkwallet.EncryptionArgs{
			ProtocolID: sdkwallet.Protocol{SecurityLevel: 1, Protocol: "anvil private home"}, KeyID: "1",
			Counterparty: sdkwallet.Counterparty{Type: sdkwallet.CounterpartyTypeAnyone},
		},
		Data: anvilmsg.PrivateHomeCanonicalBytes(record),
	}, "")
	if err != nil {
		t.Fatal(err)
	}
	record.Signature = hex.EncodeToString(sig.Signature.Serialize())
	if err := buildMessagingPolicy(cfg, nil, nil, store).PrivateHomes.ApplyAdmitted(context.Background(), record, outpoint); err != nil {
		t.Fatal(err)
	}
	return record.Member
}

// startupWiring is what main builds, in main's order, before its first
// reconcile pass: the transaction sources, the one spend verifier over
// them, and the certificate gate with its spend watch.
type startupWiring struct {
	folder    *txsource.FolderSource
	providers *txsource.Providers
	fetcher   *spv.ProofFetcher
	spends    *spendVerification
	gate      *certgate.Gate
	watch     *spendwatch.Watcher
}

func (n *startupNode) wire(t *testing.T) startupWiring {
	t.Helper()
	var w startupWiring
	var err error
	if w.folder, w.providers, w.fetcher, err = buildTxSources(n.cfg, nil, n.headers, quietLogger); err != nil {
		t.Fatal(err)
	}
	// The daemon always has a status path. Point this fixture's path at the
	// same local stub that reports its synthetic transactions known/unmined.
	w.fetcher.SetBaseURL(n.stub.srv.URL + "/" + txsource.WhatsOnChain)
	w.spends = newSpendVerification(n.proofs, w.fetcher, n.headers, w.folder, w.providers)
	var stop func()
	w.gate, w.watch, stop = wireCertificateGate(n.cfg, nil, w.spends, quietLogger)
	t.Cleanup(stop)
	if w.gate == nil || w.watch == nil {
		t.Fatal("no certificate gate was built")
	}
	return w
}

// apiServer is main's api.NewServer as far as private homes and content
// go; with a policy that has private homes, it runs the second reconcile
// pass.
func (n *startupNode) apiServer(w startupWiring, policy api.MessagingPolicy, p2p content.TxSource) *api.Server {
	return api.NewServer(api.ServerConfig{
		HeaderStore: n.headers, ProofStore: n.proofs, Logger: quietLogger, DataDir: n.cfg.Node.DataDir,
		ProofFetcher: w.fetcher, TxFolder: w.folder, Providers: w.providers, P2PTxSource: p2p,
		MsgStore: n.store, MessagingPolicy: policy, CertificateGate: wireAPICertificateGate(n.cfg, w.gate, quietLogger),
	})
}

// requireOutcome fails unless, after the named pass, a genuine spend has
// revoked the member, with its cutoff recorded, and a hostile claim has
// left it current with none; and unless every check answered.
func (n *startupNode) requireOutcome(t *testing.T, registry *anvilmsg.PrivateHomeStore, gate *certgate.Gate, c startupCase, pass string) {
	t.Helper()
	_, current, err := registry.Current(n.member)
	if err != nil {
		t.Fatal(err)
	}
	if current == c.genuine {
		t.Fatalf("after %s the member is current=%v; a genuine spend must revoke it, a hostile claim must not", pass, current)
	}
	cutoffs := 0
	if err := registry.ForEachRevocationPage(100, func(page []anvilmsg.PrivateHomeRevocation) error {
		for _, r := range page {
			if r.Member == n.member {
				cutoffs++
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	want := 0
	if c.genuine {
		want = 1
	}
	if cutoffs != want {
		t.Fatalf("after %s %d revocation cutoffs are recorded for the member, want %d", pass, cutoffs, want)
	}
	if errs := gate.Stats()["certgate_check_errors"]; errs != 0 {
		t.Fatalf("after %s certgate_check_errors = %d, want 0: a check failed instead of answering", pass, errs)
	}
}

// spendWatchStatus is GET /status's spend_watch.certgate.
func spendWatchStatus(t *testing.T, srv *api.Server) map[string]any {
	t.Helper()
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/status", nil))
	var body struct {
		SpendWatch map[string]map[string]any `json:"spend_watch"`
	}
	if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &body) != nil {
		t.Fatalf("GET /status = %d %s", rec.Code, rec.Body.String())
	}
	return body.SpendWatch["certgate"]
}
