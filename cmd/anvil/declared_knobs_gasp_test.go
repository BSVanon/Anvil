package main

import (
	"context"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/headers"
	"github.com/BSVanon/Anvil/internal/overlay/overlaytest"
	"github.com/BSVanon/Anvil/internal/overlay/v3engine"
	"github.com/BSVanon/Anvil/internal/txrelay"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-sdk/overlay"
	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
	p2pchainhash "github.com/libsv/go-p2p/chaincfg/chainhash"
	"github.com/libsv/go-p2p/wire"
)

func submitDeclaredKnobGASP(t *testing.T, eng *engine.Engine, body []byte) {
	t.Helper()
	if _, err := v3engine.Submit(t.Context(), eng, overlay.TaggedBEEF{Beef: body, Topics: []string{"tm_net"}}, engine.SubmitModeCurrent, nil); err != nil {
		t.Fatalf("source submit: %v", err)
	}
}

func declaredKnobGASPChain(t *testing.T, height uint32, stores ...*headers.Store) ([]byte, *transaction.Transaction) {
	t.Helper()
	nonmatch := script.Script{script.OpTRUE, script.OpDROP, script.OpTRUE}
	parent := overlaytest.SpendingTx(t, &transaction.TransactionOutput{Satoshis: 2, LockingScript: &nonmatch})
	parent.LockTime = declaredKnobLockTime.Add(1)
	mined := true
	parent.MerklePath = transaction.NewMerklePath(height, [][]*transaction.PathElement{{{Offset: 0, Hash: parent.TxID(), Txid: &mined}}})
	root := p2pchainhash.Hash(*parent.TxID())
	for _, store := range stores {
		previous, err := store.HashAtHeight(height - 1)
		if err != nil {
			t.Fatal(err)
		}
		if err := store.AddHeaders(height, []*wire.BlockHeader{wire.NewBlockHeader(1, previous, &root, 0x1d00ffff, 0)}); err != nil {
			t.Fatal(err)
		}
	}
	match := script.Script{script.OpTRUE}
	tx := transaction.NewTransaction()
	tx.AddInputFromTx(parent, 0, nil)
	tx.Inputs[0].UnlockingScript = &script.Script{}
	tx.AddOutput(&transaction.TransactionOutput{Satoshis: 1, LockingScript: &match})
	tx.LockTime = declaredKnobLockTime.Add(1)
	beef, err := transaction.NewBeefFromTransaction(tx)
	if err != nil {
		t.Fatal(err)
	}
	body, err := beef.AtomicBytes(tx.TxID())
	if err != nil {
		t.Fatal(err)
	}
	return body, tx
}

func hasDeclaredKnobOutput(t *testing.T, store interface {
	FindOutput(context.Context, *transaction.Outpoint, *string, *bool, bool) (*engine.Output, error)
}, tx *transaction.Transaction) bool {
	t.Helper()
	topic := "tm_net"
	output, err := store.FindOutput(t.Context(), &transaction.Outpoint{Txid: *tx.TxID(), Index: 0}, &topic, nil, false)
	return err == nil && output != nil
}

func TestDeclaredKnobsGASPProbesAndAdvancesCursorsWithoutBroadcast(t *testing.T) {
	arc := &declaredKnobARC{}
	arcServer := httptest.NewServer(arc)
	defer arcServer.Close()
	topics := map[string][2]string{"tm_net": {"all_outputs", "network_accepted"}}
	sourceHandlers, _, _, sourceStore := newDeclaredKnobEngine(t, map[string][2]string{"tm_net": {"all_outputs", ""}}, "")
	firstBody, firstTx := declaredKnobBEEF(t, 1)
	sourceStore.SetClock(func() time.Time { return time.Unix(1_000, 0) })
	submitDeclaredKnobGASP(t, sourceHandlers.Engine, firstBody)
	memberMux := http.NewServeMux()
	memberMux.HandleFunc("/requestSyncResponse", sourceHandlers.MemberRequestSyncResponse)
	memberMux.HandleFunc("/requestForeignGASPNode", sourceHandlers.MemberRequestForeignGASPNode)
	remote := syncHandlerClient{handler: memberMux}

	for _, status := range []string{"STORED", "REJECTED"} {
		t.Run(status, func(t *testing.T) {
			targetHandlers, _, _, targetStore := newDeclaredKnobEngine(t, topics, arcServer.URL)
			arc.reset(firstTx.TxID().String(), "", status)
			cursor, err := syncMemberGASPPages(t.Context(), targetHandlers.Engine, "tm_net", "peer", "http://peer.invalid", 1, memberSyncCursor{}, remote, slog.Default(), nil, targetStore)
			if err != nil || cursor.Score == 0 || cursor.After == nil {
				t.Fatalf("sync cursor=%+v err=%v", cursor, err)
			}
			if hasDeclaredKnobOutput(t, targetStore, firstTx) {
				t.Fatal("unproven transaction was admitted despite refused probe")
			}
			if posts, gets, _ := arc.calls(); posts != 0 || gets == 0 {
				t.Fatalf("sync ARC calls POST=%d GET=%d, want 0 and at least 1", posts, gets)
			}
		})
	}

	closed, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	arcURL := "http://" + closed.Addr().String()
	if err := closed.Close(); err != nil {
		t.Fatal(err)
	}
	arcClient := txrelay.NewARCClientFromBroadcastersWithOptions([]txrelay.BroadcasterEndpoint{{Kind: txrelay.BroadcasterARC, URL: arcURL}}, txrelay.Options{Cooldown: 0, CooldownSet: true})
	targetHandlers, _, targetHeaders, targetStore := newDeclaredKnobEngineWithOptions(t, topics, arcClient, false)
	outageSource, _, outageSourceHeaders, outageSourceStore := newDeclaredKnobEngine(t, map[string][2]string{"tm_net": {"all_outputs", ""}}, "")
	outageBody, outageTx := declaredKnobGASPChain(t, overlaytest.FundingHeight+1, outageSourceHeaders, targetHeaders)
	outageSourceStore.SetClock(func() time.Time { return time.Unix(2_000, 0) })
	submitDeclaredKnobGASP(t, outageSource.Engine, outageBody)
	outageMux := http.NewServeMux()
	outageMux.HandleFunc("/requestSyncResponse", outageSource.MemberRequestSyncResponse)
	outageMux.HandleFunc("/requestForeignGASPNode", outageSource.MemberRequestForeignGASPNode)
	outageRemote := syncHandlerClient{handler: outageMux}
	arc.reset(outageTx.TxID().String(), "", "SEEN_ON_NETWORK")
	before := memberSyncCursor{Score: 17}
	if got, err := syncMemberGASPPages(t.Context(), targetHandlers.Engine, "tm_net", "peer", "http://peer.invalid", 1, before, outageRemote, slog.Default(), nil, targetStore); err == nil || !got.equal(before) {
		t.Fatalf("unreachable ARC cursor=%+v err=%v, want original cursor and failure", got, err)
	}

	recovered, err := net.Listen("tcp", closed.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	recoveredARC := httptest.NewUnstartedServer(arc)
	if err := recoveredARC.Listener.Close(); err != nil {
		t.Fatal(err)
	}
	recoveredARC.Listener = recovered
	recoveredARC.Start()
	defer recoveredARC.Close()
	arc.reset(outageTx.TxID().String(), "", "SEEN_ON_NETWORK")
	cursor, err := syncMemberGASPPages(t.Context(), targetHandlers.Engine, "tm_net", "peer", "http://peer.invalid", 1, before, outageRemote, slog.Default(), nil, targetStore)
	if err != nil {
		t.Fatal(err)
	}
	if !hasDeclaredKnobOutput(t, targetStore, outageTx) {
		t.Fatal("same GASP item was not admitted after ARC recovered")
	}
	secondBody, secondTx := declaredKnobGASPChain(t, overlaytest.FundingHeight+2, outageSourceHeaders, targetHeaders)
	outageSourceStore.SetClock(func() time.Time { return time.Unix(2_001, 0) })
	submitDeclaredKnobGASP(t, outageSource.Engine, secondBody)
	arc.reset(secondTx.TxID().String(), "", "SEEN_ON_NETWORK")
	if _, err := syncMemberGASPPages(t.Context(), targetHandlers.Engine, "tm_net", "peer", "http://peer.invalid", 1, cursor, outageRemote, slog.Default(), nil, targetStore); err != nil {
		t.Fatal(err)
	}
	if !hasDeclaredKnobOutput(t, targetStore, secondTx) {
		t.Fatal("next-cycle network-accepted GASP item was not admitted")
	}
	if posts, _, _ := arc.calls(); posts != 0 {
		t.Fatalf("GASP issued %d ARC POSTs, want zero", posts)
	}
}
