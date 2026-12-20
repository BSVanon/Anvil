package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/overlay/lookupguard"
	"github.com/BSVanon/Anvil/internal/overlay/overlaytest"
	"github.com/BSVanon/Anvil/internal/overlay/routeguard"
	"github.com/BSVanon/Anvil/internal/overlay/v3engine"
	"github.com/bsv-blockchain/go-sdk/overlay/lookup"
	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/bsv-blockchain/go-sdk/util"
	"github.com/stretchr/testify/require"
)

func TestSlowSidecarSubmitReleasesLargeBodySlot(t *testing.T) {
	for _, unknownLength := range []bool{false, true} {
		t.Run(fmt.Sprintf("unknown length %t", unknownLength), func(t *testing.T) {
			entered, release := make(chan struct{}), make(chan struct{})
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.Copy(io.Discard, r.Body)
				close(entered)
				select {
				case <-release:
				case <-r.Context().Done():
				}
				_, _ = w.Write([]byte(`{"admit":[0]}`))
			}))
			defer upstream.Close()
			defer func() {
				select {
				case <-release:
				default:
					close(release)
				}
			}()
			reg, _ := overlayDecisionRegistry(t, upstream.URL)
			h, _, _, _ := newDeclaredKnobEngineWithConfig(t, decisionTopics(), nil, false, func(c *v3engine.Config) { c.Sidecars = reg })
			h.Guard = routeguard.New(routeguard.MemoryBudget-routeguard.ExecAllowance, 1, 1, 500*time.Millisecond)
			request := func(topic string, chunked bool) *http.Request {
				beef, _ := declaredKnobBEEF(t, 1)
				body := append(util.VarInt(len(beef)).Bytes(), beef...)
				body = append(body, bytes.Repeat([]byte{'x'}, int(routeguard.BigBody))...)
				req := httptest.NewRequest(http.MethodPost, "/submit", bytes.NewReader(body))
				if chunked {
					req.ContentLength = -1
				}
				req.Header.Set("Content-Type", "application/octet-stream")
				req.Header.Set("X-Topics", `["`+topic+`"]`)
				req.Header.Set("X-Includes-Off-Chain-Values", "true")
				return req
			}
			bound, unbound := request("tm_bound", unknownLength), request("tm_other", false)
			bound.RemoteAddr, unbound.RemoteAddr = "192.0.2.1:1234", "198.51.100.1:1234"
			waiting := httptest.NewRecorder()
			done := make(chan struct{})
			go func() {
				defer close(done)
				h.Submit(waiting, bound)
			}()
			select {
			case <-entered:
			case <-time.After(5 * time.Second):
				t.Fatal("large submit did not reach the sidecar")
			}
			require.Positive(t, h.Guard.Reserved())
			other := httptest.NewRecorder()
			h.Submit(other, unbound)
			close(release)
			select {
			case <-done:
			case <-time.After(5 * time.Second):
				t.Fatal("large submit did not resume")
			}
			require.Equal(t, http.StatusOK, other.Code, other.Body.String())
			require.Equal(t, http.StatusOK, waiting.Code, waiting.Body.String())
			require.Zero(t, h.Guard.Reserved())
		})
	}
}

func TestBoundBinaryLookupSharesHydratedBEEFAndContinues(t *testing.T) {
	var selected []string
	selectionReady := make(chan struct{})
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-selectionReady
		_ = json.NewEncoder(w).Encode(map[string][]string{"outpoints": selected})
	}))
	defer upstream.Close()
	reg, _ := overlayDecisionRegistry(t, upstream.URL)
	h, _, _, store := newDeclaredKnobEngineWithConfig(t, decisionTopics(), nil, false, func(c *v3engine.Config) { c.Sidecars = reg })

	insert := func(count, size int) *transaction.Transaction {
		t.Helper()
		large := script.Script(bytes.Repeat([]byte{script.OpNOP}, size))
		small := script.Script{script.OpTRUE}
		outputs := []*transaction.TransactionOutput{{Satoshis: 1, LockingScript: &large}}
		indexes := []uint32{0}
		for i := 1; i < count; i++ {
			outputs = append(outputs, &transaction.TransactionOutput{Satoshis: 1, LockingScript: &small})
			indexes = append(indexes, uint32(i))
		}
		tx := overlaytest.SpendingTx(t, outputs...)
		beef, err := transaction.NewBeefFromTransaction(tx)
		require.NoError(t, err)
		require.NoError(t, store.InsertOutputs(t.Context(), "tm_bound", tx.TxID(), indexes, nil, beef, nil))
		return tx
	}
	repeated := insert(32, 384<<10)
	middle := insert(1, 4<<20)
	last := insert(1, (4<<20)+4)
	selected = []string{repeated.TxID().String() + ".999"} // No admitted output here.
	for i := range 32 {
		selected = append(selected, fmt.Sprintf("%s.%d", repeated.TxID(), i))
	}
	selected = append(selected, middle.TxID().String()+".0", last.TxID().String()+".0")
	close(selectionReady)

	question := &lookup.LookupQuestion{Service: "ls_bound", Query: json.RawMessage(`{}`)}
	page, err := lookupguard.LookupForWire(t.Context(), h.Engine, question, 0, true)
	require.NoError(t, err)
	require.True(t, page.Truncated)
	require.Equal(t, 34, page.Next)
	require.Len(t, page.Answer.Outputs, 33)
	buffers := make(map[*byte]bool)
	var bytesHeld int64
	for i, item := range page.Answer.Outputs {
		if i < 32 {
			require.Equal(t, uint32(i), item.OutputIndex)
			require.True(t, &item.Beef[0] == &page.Answer.Outputs[0].Beef[0])
		}
		if ptr := &item.Beef[0]; !buffers[ptr] {
			buffers[ptr] = true
			bytesHeld += int64(cap(item.Beef))
		}
	}
	require.LessOrEqual(t, bytesHeld, routeguard.LookupAllowance)
	require.Greater(t, int64(len(page.Answer.Outputs[0].Beef))*32, routeguard.LookupAllowance)

	query := func(cursor string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/lookup", bytes.NewBufferString(`{"service":"ls_bound","query":{}}`))
		req.Header.Set("x-aggregation", "yes")
		req.Header.Set(lookupguard.CursorHeader, cursor)
		h.Lookup(w, req)
		require.Equal(t, http.StatusOK, w.Code)
		require.LessOrEqual(t, int64(w.Body.Len()), routeguard.LookupAllowance)
		return w
	}
	first := query("")
	require.Equal(t, strconv.Itoa(page.Next), first.Header().Get(lookupguard.CursorHeader))
	require.Equal(t, byte(33), first.Body.Bytes()[0])
	next := query(first.Header().Get(lookupguard.CursorHeader))
	require.Empty(t, next.Header().Get(lookupguard.CursorHeader))
	require.Equal(t, byte(1), next.Body.Bytes()[0])
	require.Equal(t, last.TxID().String(), fmt.Sprintf("%x", next.Body.Bytes()[1:33]))
}
