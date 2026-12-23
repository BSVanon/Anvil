package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BSVanon/Anvil/internal/api"
	"github.com/BSVanon/Anvil/internal/config"
	"github.com/BSVanon/Anvil/internal/overlay/publication"
	"github.com/bsv-blockchain/go-sdk/overlay"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/bsv-blockchain/go-sdk/wallet"
)

const advertRevokePath = "/admin/adverts/revoke"

func pendingAdvertID(t *testing.T, status int, body []byte) string {
	t.Helper()
	var reply api.AdvertRevokeResult
	if status != http.StatusAccepted || json.Unmarshal(body, &reply) != nil || reply.Status != "pending" || reply.TxID == "" {
		t.Fatalf("expected a pending revoke with its txid, got %d %s", status, body)
	}
	return reply.TxID
}

func TestAdvertRevokeRetiredRetryUsesSignedBEEF(t *testing.T) {
	f := newAdvertAdminFixture(t)
	key, err := ec.NewPrivateKey()
	if err != nil {
		t.Fatal(err)
	}
	retired, _ := f.advertiser(t, key, advertOldDomain)
	ship := f.mint(t, retired, overlay.ProtocolSHIP, "tm_example")
	slap := f.mint(t, retired, overlay.ProtocolSLAP, "ls_example")
	bundle := advertTestBundle(t, key)
	req := map[string]any{"outpoints": []string{ship.String(), slap.String()}, "identity_bundle": bundle, "passphrase": advertPass}
	path := filepath.Join(f.ops.DataDir, publication.JournalFileName)
	submit := f.ops.Submit
	var firstBEEF []byte
	f.ops.Submit = func(ctx context.Context, tagged overlay.TaggedBEEF) error {
		record, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		assertNoAdvertSecret(t, key, record)
		info, err := os.Stat(path)
		if err != nil || info.Mode().Perm() != 0600 {
			t.Fatalf("journal permissions: %v, %v", info, err)
		}
		var held struct {
			Entries []struct{ Original struct{ Signed []byte } }
		}
		if json.Unmarshal(record, &held) != nil || len(held.Entries) != 1 || !bytes.Equal(tagged.Beef, held.Entries[0].Original.Signed) {
			t.Fatal("signed BEEF was not recorded before submission")
		}
		if firstBEEF == nil {
			firstBEEF = bytes.Clone(tagged.Beef)
			return errors.New("temporary overlay refusal")
		}
		if !bytes.Equal(firstBEEF, tagged.Beef) {
			t.Fatal("retry did not resubmit identical BEEF")
		}
		return submit(ctx, tagged)
	}
	first := f.request(t, "POST", advertRevokePath, "[::1]:1234", advertTestToken, req)
	txid := pendingAdvertID(t, first.Code, first.Body.Bytes())
	if f.wallet.sendCalls != 0 || firstBEEF != nil {
		t.Fatal("wallet sent or the node admitted the revoke before it settled")
	}
	// Once settled, the first admission is refused and the retry repeats it.
	settleAdvertEntries(t, f.ops.DataDir)
	if refused := f.request(t, "POST", advertRevokePath, "[::1]:1234", advertTestToken, req); pendingAdvertID(t, refused.Code, refused.Body.Bytes()) != txid || firstBEEF == nil {
		t.Fatalf("settled withdrawal skipped its first admission: %d %s", refused.Code, refused.Body)
	}
	req["outpoints"] = []string{slap.String(), ship.String()}
	second := f.request(t, "POST", advertRevokePath, "[::1]:1234", advertTestToken, req)
	var reply api.AdvertRevokeResult
	if second.Code != 200 || json.Unmarshal(second.Body.Bytes(), &reply) != nil || reply.TxID != txid || len(reply.Revoked) != 2 ||
		f.wallet.createCalls != 1 || f.wallet.signCalls != 1 || f.wallet.sendCalls != 0 {
		t.Fatalf("two-input retry = %d %s", second.Code, second.Body)
	}
	f.lookup(t, "ls_ship", `{"topics":["tm_example"]}`)
	f.lookup(t, "ls_slap", `{"service":"ls_example"}`)
}

func TestAdvertRevokeRestartAfterLocalSpend(t *testing.T) {
	f := newAdvertAdminFixture(t)
	minted := f.mint(t, f.adv, overlay.ProtocolSHIP, "tm_example")
	submit := f.ops.Submit
	f.ops.Submit = func(ctx context.Context, tagged overlay.TaggedBEEF) error {
		if err := submit(ctx, tagged); err != nil {
			t.Fatalf("local admission before interruption: %v", err)
		}
		return errors.New("interrupted after local spend")
	}
	first := f.postOutpoint(t, minted)
	txid := pendingAdvertID(t, first.Code, first.Body.Bytes())
	// Not settled yet, so not admitted locally.
	f.lookup(t, "ls_ship", `{"topics":["tm_example"]}`, minted)
	settleAdvertEntries(t, f.ops.DataDir)
	if interrupted := f.postOutpoint(t, minted); pendingAdvertID(t, interrupted.Code, interrupted.Body.Bytes()) != txid {
		t.Fatal("the settled withdrawal changed its txid")
	}
	f.lookup(t, "ls_ship", `{"topics":["tm_example"]}`)
	if f.wallet.sendCalls != 0 {
		t.Fatal("wallet sent the withdrawal after interrupted admission")
	}

	cfg := &config.Config{}
	cfg.Node.PublicURL, cfg.Node.DataDir = f.adv.HostingURL, f.ops.DataDir
	rt := &nodeRuntime{cfg: cfg, logger: newFederationTestLogger(), v3Eng: f.eng, shipStore: f.seed.ship,
		slapStore: f.seed.slap, anvilStore: f.seed.store, nodePoster: newAdvertTestPoster(cfg.Node.DataDir)}
	rt.wireAdminAdvertisements(f.adv.Wallet, f.wallet.actionState, nil)
	t.Cleanup(rt.close)
	assertAdvertDone(t, cfg.Node.DataDir, txid)
	f.server = f.newServer(t, rt.advertOps, false)
	result := f.postOutpoint(t, minted)
	var receipt api.AdvertRevokeResult
	if result.Code != http.StatusOK || json.Unmarshal(result.Body.Bytes(), &receipt) != nil || receipt.TxID != txid ||
		receipt.FeeSatoshis != advertFee || f.wallet.createCalls != 1 || f.wallet.signCalls != 1 || f.wallet.sendCalls != 0 || f.wallet.abortCalls != 0 {
		t.Fatalf("restart/retry did not finish the original action: %d %s", result.Code, result.Body)
	}
}

type advertStopBeforeSign struct{ wallet.Interface }

func (w advertStopBeforeSign) SignAction(context.Context, wallet.SignActionArgs, string) (*wallet.SignActionResult, error) {
	return nil, errors.New("interrupted before signing")
}

func TestAdvertRevokeRecoveryAbortsKeptReferenceOnce(t *testing.T) {
	f := newAdvertAdminFixture(t)
	minted := f.mint(t, f.adv, overlay.ProtocolSHIP, "tm_example")
	f.adv.Wallet = advertStopBeforeSign{Interface: f.wallet}
	f.wallet.abortErr = errors.New("wallet offline during initial cleanup")
	first := f.postOutpoint(t, minted)
	if first.Code != http.StatusServiceUnavailable || f.wallet.abortCalls != 1 || f.wallet.aborted {
		t.Fatalf("initial request did not leave its unsigned reservation: %d %s", first.Code, first.Body)
	}
	path := filepath.Join(f.ops.DataDir, publication.JournalFileName)
	kept, err := os.ReadFile(path)
	if err != nil || !strings.Contains(string(kept), `"reference":`) {
		t.Fatalf("missing kept reference: %v", err)
	}
	f.wallet.abortErr = nil
	rt := f.adminRuntime(t, newAdvertTestPoster(f.ops.DataDir), newAdvertFixtureConfig(f.ops.DataDir, f.adv.HostingURL))
	rt.wireAdminAdvertisements(f.adv.Wallet, f.wallet.actionState, nil)
	restarted := rt.advertOps
	for range 2 {
		if err := restarted.RecoverRevocation(t.Context()); err != nil {
			t.Fatal(err)
		}
		if f.wallet.abortCalls != 2 || !f.wallet.aborted || f.wallet.signCalls != 0 || f.wallet.sendCalls != 0 {
			t.Fatalf("startup cleanup calls: abort/sign/send %d/%d/%d", f.wallet.abortCalls, f.wallet.signCalls, f.wallet.sendCalls)
		}
	}
	if entries, err := restarted.Poster.Entries(); err != nil || len(entries) != 0 {
		t.Fatalf("cleanup did not remove the reference: %d entries (%v)", len(entries), err)
	}
	assertNoLegacyAdvertFiles(t, restarted.DataDir)
}
