package main

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/BSVanon/Anvil/internal/overlay/overlaytest"
	"github.com/BSVanon/Anvil/internal/overlay/topics"
	"github.com/bsv-blockchain/go-overlay-discovery-services/pkg/ship"
	"github.com/bsv-blockchain/go-overlay-discovery-services/pkg/slap"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/bsv-blockchain/go-sdk/transaction/template/pushdrop"
	"github.com/bsv-blockchain/go-sdk/wallet"
	"github.com/stretchr/testify/require"
)

var submitTLookupSubjects = []string{
	submitTService, identityTService, topics.UMPLookupServiceName, topics.KVStoreLookupServiceName,
	topics.UHRPLookupServiceName, topics.MessageBoxLookupServiceName, ship.Service, slap.Service,
}

type submitTCallbackFixture struct {
	tx    *transaction.Transaction
	topic string
	query faultQuery
}

func submitTCallbackInput(t *testing.T, service string) submitTCallbackFixture {
	t.Helper()
	keys := newIdentityTFixture(t)
	pub := keys.subjectKey.Compressed()
	protocol := wallet.Protocol{SecurityLevel: wallet.SecurityLevelEveryApp, Protocol: "fixture record"}
	lock := func(sign bool, fields ...[]byte) *script.Script {
		t.Helper()
		pd := pushdrop.PushDrop{Wallet: keys.subject}
		s, err := pd.Lock(t.Context(), fields, protocol, "1", wallet.Counterparty{Type: wallet.CounterpartyTypeAnyone},
			false, sign, pushdrop.LockBefore)
		require.NoError(t, err)
		return s
	}
	var tx *transaction.Transaction
	var locking *script.Script
	topic := "tm_" + strings.TrimPrefix(service, "ls_")
	var query any = map[string]any{}
	const host = "https://fixture.example.test"
	switch service {
	case submitTService:
		tx = submitTTx(t, 2750)
	case identityTService:
		tx = keys.tx(t, 75, true)
		query = map[string]string{"outpoint": identityTPoint(tx, 0).String()}
	case topics.UMPLookupServiceName:
		hash := bytes.Repeat([]byte{0x32}, 32)
		locking = lock(false, []byte{1}, []byte{2}, []byte{3}, []byte{4}, []byte{5}, []byte{6},
			hash, hash, []byte{9}, []byte{10}, []byte{11})
		query = topics.UMPLookupQuery{PresentationHash: hex.EncodeToString(hash)}
	case topics.KVStoreLookupServiceName:
		raw, err := json.Marshal(protocol)
		require.NoError(t, err)
		locking = lock(true, raw, []byte("key"), []byte("value"), pub)
		query = topics.KVStoreLookupQuery{Key: "key"}
	case topics.MessageBoxLookupServiceName:
		locking = lock(true, pub, []byte(host))
		query = topics.MessageBoxLookupQuery{IdentityKey: hex.EncodeToString(pub)}
	case topics.UHRPLookupServiceName:
		hash := strings.Repeat("61", 32)
		raw, err := topics.BuildUHRPScript(hash, host+"/file", "text/plain")
		require.NoError(t, err)
		locking = script.NewFromBytes(raw)
		query = topics.UHRPLookupQuery{ContentHash: hash}
	case ship.Service:
		locking = lock(false, []byte(ship.Identifier), pub, []byte(host), []byte(submitTDeclared))
		query = map[string]bool{"findAll": true}
	case slap.Service:
		locking = lock(false, []byte(slap.Identifier), pub, []byte(host), []byte(submitTService))
		query = map[string]bool{"findAll": true}
	default:
		t.Fatalf("registered service %q needs a callback fixture", service)
	}
	if locking != nil {
		tx = overlaytest.SpendingTx(t, &transaction.TransactionOutput{LockingScript: locking, Satoshis: 1})
	}
	body, err := json.Marshal(query)
	require.NoError(t, err)
	return submitTCallbackFixture{tx, topic, faultQuery{service, body}}
}

func submitTCallbackNode(t *testing.T, service string, fixture submitTCallbackFixture) (*faultNode, engine.LookupService, *engine.OutputAdmittedByTopic) {
	t.Helper()
	n := submitTDeclaredNode(t, false)
	registered := n.rt.v3Eng.ListLookupServiceProviders()
	require.Len(t, registered, len(submitTLookupSubjects), "each registered lookup needs a callback fixture")
	callback, ok := n.rt.v3Eng.GetLookupService(service)
	require.True(t, ok)
	beef, err := transaction.NewBeefFromTransaction(fixture.tx)
	require.NoError(t, err)
	require.NoError(t, n.rt.anvilStore.InsertOutputs(t.Context(), fixture.topic, fixture.tx.TxID(), []uint32{0}, nil, beef, nil))
	atomic, err := beef.AtomicBytes(fixture.tx.TxID())
	require.NoError(t, err)
	return n, callback, &engine.OutputAdmittedByTopic{Topic: fixture.topic, AtomicBEEF: atomic}
}

func submitTRepeatCallbacks(t *testing.T, service string) error {
	fixture := submitTCallbackInput(t, service)
	point := identityTPoint(fixture.tx, 0)
	n, callback, admission := submitTCallbackNode(t, service, fixture)
	ctx := t.Context()
	admit := func() error { return callback.OutputAdmittedByTopic(ctx, admission) }
	spend := &engine.OutputSpent{Topic: fixture.topic, Outpoint: &point, SpendingTxid: fixture.tx.TxID(), UnlockingScript: &script.Script{}, SpendingAtomicBEEF: admission.AtomicBEEF}
	snapshot := func() []faultResponse { return submitTReadQuery(n, fixture.query) }

	require.NoError(t, admit())
	first := snapshot()
	require.NoError(t, submitTHasOutput(t, first, point, true, "ER5"), "fixture must index a real row")
	n.journal.arm(faultNoFault, 0, nil)
	err := admit()
	steps := n.journal.disarm()
	require.NoError(t, err)
	result := errors.Join(
		faultCheckRule("ER5", "repeated admission changed a lookup answer or claim", slices.EqualFunc(first, snapshot(),
			func(a, b faultResponse) bool {
				return a.Status == b.Status && bytes.Equal(a.Body, b.Body) && a.Complete == b.Complete
			})),
		faultCheckRule("ER5", "repeated admission rewrote a built-in primary or its indexes",
			service == submitTService || !slices.Contains(steps, faultBeforeWrite)),
	)
	for _, event := range []struct {
		name string
		send func() error
	}{
		{"block-height", func() error { return callback.OutputBlockHeightUpdated(ctx, fixture.tx.TxID(), 1, 0) }},
		{"spend", func() error { return callback.OutputSpent(ctx, spend) }},
		{"history", func() error { return callback.OutputNoLongerRetainedInHistory(ctx, &point, fixture.topic) }},
		{"evict", func() error { return callback.OutputEvicted(ctx, &point) }},
	} {
		require.NoError(t, admit(), "seed an active row for %s", event.name)
		require.NoError(t, event.send(), "first %s callback", event.name)
		once := snapshot()
		if second := event.send(); second != nil {
			result = errors.Join(result, faultCheckRule("ER5", fmt.Sprintf("repeat %s returned %v", event.name, second), false))
		} else {
			result = errors.Join(result, faultCheckRule("ER5", "repeat "+event.name+" changed a lookup answer",
				slices.EqualFunc(once, snapshot(), func(a, b faultResponse) bool { return a.Status == b.Status && bytes.Equal(a.Body, b.Body) })))
		}
	}
	return result
}

func submitTMinimalSpend(t *testing.T, service string) error {
	fixture := submitTCallbackInput(t, service)
	point := identityTPoint(fixture.tx, 0)
	spender := submitTSpend(fixture.tx, submitTOutput(1, script.OpFALSE))
	run := func(t *testing.T, thin bool) error {
		n, callback, admission := submitTCallbackNode(t, service, fixture)
		require.NoError(t, callback.OutputAdmittedByTopic(t.Context(), admission))
		require.NoError(t, submitTHasOutput(t, submitTReadQuery(n, fixture.query), point, true, "ER5"))
		event := &engine.OutputSpent{Topic: fixture.topic, Outpoint: &point, SpendingTxid: spender.TxID()}
		if !thin {
			var err error
			event.SpendingAtomicBEEF, err = spender.AtomicBEEF(false)
			require.NoError(t, err)
			event.UnlockingScript = spender.Inputs[0].UnlockingScript
		}
		var err error
		accepted := func() (ok bool) {
			defer func() {
				if p := recover(); p != nil {
					err = fmt.Errorf("panic: %v", p)
				}
			}()
			err = callback.OutputSpent(t.Context(), event)
			return err == nil
		}()
		return errors.Join(
			faultCheckRule("ER5", fmt.Sprintf("spend callback refused payload: %v", err), accepted),
			submitTHasOutput(t, submitTReadQuery(n, fixture.query), point, false, "ER5"),
		)
	}
	t.Run("full-payload", func(t *testing.T) { require.NoError(t, run(t, false)) })
	return run(t, true)
}
