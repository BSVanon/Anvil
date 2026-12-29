package main

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/overlay/limits"
	"github.com/BSVanon/Anvil/internal/overlay/overlaytest"
	"github.com/BSVanon/Anvil/internal/overlay/peerhygiene"
	"github.com/BSVanon/Anvil/internal/overlay/v3engine"
	"github.com/BSVanon/Anvil/internal/sidecar"
	"github.com/BSVanon/Anvil/internal/txrelay"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/overlay"
	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/stretchr/testify/require"
)

func decisionBEEFAtSize(t *testing.T, size, matches int) ([]byte, *transaction.Transaction) {
	t.Helper()
	return decisionBEEFAtSizeWithProof(t, size, matches, func(*transaction.Transaction) {})
}

func decisionBEEFAtSizeWithProof(t *testing.T, size, matches int, attachProof func(*transaction.Transaction)) ([]byte, *transaction.Transaction) {
	t.Helper()
	makeBEEF := func(payload int) ([]byte, *transaction.Transaction) {
		// One large data push keeps the output nonmatching and its script cost small.
		data := make(script.Script, 5+payload)
		data[0] = script.OpPUSHDATA4
		binary.LittleEndian.PutUint32(data[1:5], uint32(payload))
		match := script.Script{script.OpTRUE}
		outputs := make([]*transaction.TransactionOutput, 0, matches+1)
		for range matches {
			outputs = append(outputs, &transaction.TransactionOutput{Satoshis: 1, LockingScript: &match})
		}
		outputs = append(outputs, &transaction.TransactionOutput{Satoshis: 1, LockingScript: &data})
		tx := overlaytest.SpendingTx(t, outputs...)
		attachProof(tx)
		beef, err := transaction.NewBeefFromTransaction(tx)
		require.NoError(t, err)
		body, err := beef.AtomicBytes(tx.TxID())
		require.NoError(t, err)
		return body, tx
	}
	const sample = 1 << 16 // same script-length varint width as the large fixture
	base, _ := makeBEEF(sample)
	body, tx := makeBEEF(size - (len(base) - sample))
	require.Len(t, body, size)
	return body, tx
}

// sizeAdmissionRequest is what sizeDecisionFilter reads of an admission request.
type sizeAdmissionRequest struct {
	Txid    string
	Outputs []uint32
	BEEF    int // decoded length of the beef field
}

// readSizeAdmissionRequest reads a request the way the node writes it (the beef
// field last, as base64) without decoding the beef: the node's whole decision
// must finish inside the side-car decision deadline, 3 s, and decoding a
// near-limit body field by field in this server takes most of that under the
// race detector, so a loaded host timed the node's decision out here and
// reported the filter unavailable. The decoded length comes from the base64
// text, which is exact.
func readSizeAdmissionRequest(body io.Reader) (sizeAdmissionRequest, error) {
	raw, err := io.ReadAll(body)
	if err != nil {
		return sizeAdmissionRequest{}, err
	}
	const marker = `"beef":"`
	at := bytes.LastIndex(raw, []byte(marker))
	if at < 0 || !bytes.HasSuffix(raw, []byte(`"}`)) {
		return sizeAdmissionRequest{}, errors.New("no beef field at the end of the request")
	}
	encoded := raw[at+len(marker) : len(raw)-2]
	head := append(append([]byte(nil), raw[:at]...), `"beef":""}`...)
	var fields struct {
		Txid    string
		Outputs []uint32
	}
	if err := json.Unmarshal(head, &fields); err != nil {
		return sizeAdmissionRequest{}, err
	}
	if len(encoded)%4 != 0 {
		return sizeAdmissionRequest{}, errors.New("beef is not padded base64")
	}
	size := len(encoded) / 4 * 3
	for padding := 0; padding < 2 && len(encoded) > padding && encoded[len(encoded)-1-padding] == '='; padding++ {
		size--
	}
	return sizeAdmissionRequest{Txid: fields.Txid, Outputs: fields.Outputs, BEEF: size}, nil
}

func sizeDecisionFilter(t *testing.T) (*sidecar.Registry, func(string) []int) {
	t.Helper()
	var mu sync.Mutex
	sizes := make(map[string][]int)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/health" {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		req, err := readSizeAdmissionRequest(r.Body)
		if err != nil || len(req.Outputs) == 0 {
			t.Errorf("read admission request %s: %v", r.URL.Path, err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		mu.Lock()
		sizes[req.Txid] = append(sizes[req.Txid], req.BEEF)
		mu.Unlock()
		_, _ = io.WriteString(w, `{"admit":[0]}`)
	}))
	t.Cleanup(server.Close)
	reg, _ := overlayDecisionRegistry(t, server.URL)
	return reg, func(txid string) []int {
		mu.Lock()
		defer mu.Unlock()
		return append([]int(nil), sizes[txid]...)
	}
}

func TestSubmitSidecarAdmissionSize(t *testing.T) {
	topic := "tm_bound"
	reg, calls := sizeDecisionFilter(t)
	arc := &declaredKnobARC{}
	network := httptest.NewServer(arc)
	t.Cleanup(network.Close)
	mempool := txrelay.NewMempool()
	h, _, _, store := newDeclaredKnobEngineWithConfig(t,
		map[string][]byte{topic: declaredKnobJSON(topic, "all_outputs", "network_accepted")},
		txrelay.NewARCClient(network.URL, ""), true, func(c *v3engine.Config) { c.Sidecars = reg }, mempool)

	funding := overlaytest.FundingTx()
	fundingBEEF, err := transaction.NewBeefFromTransaction(funding)
	require.NoError(t, err)
	require.NoError(t, store.InsertOutputs(t.Context(), topic, funding.TxID(), []uint32{0}, nil, fundingBEEF, nil))

	big, bigTx := decisionBEEFAtSize(t, int(limits.MaxSubmitBody)+1, 2)
	// A regular BEEF fits the HTTP limit but gains an Atomic header on admission.
	wire := big[4+chainhash.HashSize:]
	require.Less(t, int64(len(wire)), limits.MaxSubmitBody)
	refusal := submitDecision(h, wire, `["tm_bound"]`)
	requireKnobRefusal(t, refusal.Code, refusal.Body.Bytes(), "topic_tx_beef_too_large")
	require.Empty(t, refusal.Header().Get("Retry-After"))
	require.Empty(t, calls(bigTx.TxID().String()))
	require.False(t, reg.AdmissionPaused(topic))
	applied, err := store.DoesAppliedTransactionExist(t.Context(), &overlay.AppliedTransaction{Topic: topic, Txid: bigTx.TxID()})
	require.NoError(t, err)
	require.False(t, applied)
	out, err := store.FindOutputsForTransaction(t.Context(), bigTx.TxID(), false)
	require.NoError(t, err)
	require.Empty(t, out)
	unspent := false
	_, err = store.FindOutput(t.Context(), &transaction.Outpoint{Txid: *funding.TxID()}, &topic, &unspent, false)
	require.NoError(t, err)
	_, relayed := mempool.Get(bigTx.TxID().String())
	require.False(t, relayed)
	posts, gets, _ := arc.calls()
	require.Zero(t, posts)
	require.Zero(t, gets)

	small, smallTx := declaredKnobBEEF(t, 1)
	arc.reset(smallTx.TxID().String(), "SEEN_ON_NETWORK", "")
	response := submitDecision(h, small, `["tm_bound"]`)
	require.Equal(t, http.StatusOK, response.Code, response.Body.String())
	require.Equal(t, []int{len(small)}, calls(smallTx.TxID().String()))

	near, nearTx := decisionBEEFAtSize(t, int(limits.MaxSubmitBody)-1, 2)
	arc.reset(nearTx.TxID().String(), "SEEN_ON_NETWORK", "")
	response = submitDecision(h, near, `["tm_bound"]`)
	require.Equal(t, http.StatusOK, response.Code, response.Body.String())
	require.Equal(t, []int{len(near)}, calls(nearTx.TxID().String()))
	var steak map[string]struct{ OutputsToAdmit []uint32 }
	require.NoError(t, json.Unmarshal(response.Body.Bytes(), &steak))
	require.Equal(t, []uint32{0}, steak[topic].OutputsToAdmit)
}

func TestGASPSidecarAdmissionSize(t *testing.T) {
	topic := "tm_bound"
	topics := map[string][]byte{topic: decisionTopics()[topic]}
	source, _, _, sourceStore := newDeclaredKnobEngineWithConfig(t, topics, nil, false, nil)
	tooLarge, bigTx := decisionBEEFAtSize(t, int(limits.MaxSubmitBody)+1, 1)
	near, nearTx := decisionBEEFAtSize(t, int(limits.MaxSubmitBody)-1, 2)
	small, smallTx := declaredKnobBEEF(t, 1)
	for i, body := range [][]byte{tooLarge, near, small} {
		sourceStore.SetClock(func() time.Time { return time.Unix(1000+int64(i), 0) })
		_, err := v3engine.Submit(t.Context(), source.Engine, overlay.TaggedBEEF{Topics: []string{topic}, Beef: body}, engine.SubmitModeHistorical, nil)
		require.NoError(t, err)
	}
	// The peer offers only output 0. Replaying its BEEF still presents both
	// matching outputs to the target filter.
	refused := transaction.Outpoint{Txid: *nearTx.TxID(), Index: 1}
	require.NoError(t, sourceStore.DeleteOutput(t.Context(), &refused, topic))
	mux := canonicalGASPMux(source.Engine)
	mux.HandleFunc("/member/requestSyncResponse", source.MemberRequestSyncResponse)
	mux.HandleFunc("/member/requestForeignGASPNode", source.MemberRequestForeignGASPNode)
	client := &gaspPeerClient{handler: mux}

	for _, named := range []bool{false, true} {
		name := "standard"
		if named {
			name = "named"
		}
		t.Run(name, func(t *testing.T) {
			reg, calls := sizeDecisionFilter(t)
			target, _, _, store := newDeclaredKnobEngineWithConfig(t, topics, nil, false, func(c *v3engine.Config) { c.Sidecars = reg })
			target.Engine.SyncConfiguration = map[string]engine.SyncConfiguration{topic: {Peers: []string{standardSyncPeer}, Concurrency: 1}}
			var logs bytes.Buffer
			logger := slog.New(slog.NewTextHandler(&logs, nil))
			backoff := peerhygiene.NewSyncBackoff(time.Millisecond, time.Second)
			stats := &gaspRunStats{}
			ctx := withGASPGraphLimits(t.Context(), gaspGraphLimits{bytes: 40 << 20})
			if named {
				require.NoError(t, syncNamedPeersRun(ctx, target.Engine, []string{standardSyncPeer}, client, client, logger, nil, backoff, stats))
				score, after, err := store.GetMemberSyncCursor(ctx, standardSyncPeer, topic)
				require.NoError(t, err)
				require.Equal(t, float64(1002), score, logs.String())
				require.Equal(t, &transaction.Outpoint{Txid: *smallTx.TxID()}, after)
			} else {
				require.NoError(t, syncStandardPeersRun(ctx, target.Engine, client, logger, nil, backoff, stats))
				score, err := store.GetLastInteraction(ctx, standardSyncPeer, topic)
				require.NoError(t, err)
				require.Equal(t, float64(1002), score, logs.String())
			}

			skipped := transaction.Outpoint{Txid: *bigTx.TxID()}
			require.Contains(t, logs.String(), `skipped_1="`+sidecar.ErrAdmissionRequestTooLarge.Error()+`"`)
			require.NotContains(t, logs.String(), skipped.Txid.String())
			require.Zero(t, stats.failed)
			require.False(t, reg.AdmissionPaused(topic))
			require.Empty(t, calls(bigTx.TxID().String()))
			_, err := store.FindOutput(ctx, &skipped, &topic, nil, false)
			require.ErrorIs(t, err, engine.ErrNotFound)
			for _, tx := range []*transaction.Transaction{nearTx, smallTx} {
				_, err := store.FindOutput(ctx, &transaction.Outpoint{Txid: *tx.TxID()}, &topic, nil, false)
				require.NoError(t, err)
			}
			_, err = store.FindOutput(ctx, &refused, &topic, nil, false)
			require.ErrorIs(t, err, engine.ErrNotFound)
			require.Equal(t, []int{len(near), len(near)}, calls(nearTx.TxID().String()))
			require.Equal(t, []int{len(small), len(small)}, calls(smallTx.TxID().String()))
		})
	}
}
