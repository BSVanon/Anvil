package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/doctor"
	"github.com/BSVanon/Anvil/internal/overlay/storage"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/stretchr/testify/require"
	"github.com/syndtr/goleveldb/leveldb"
)

const submitT3103Score = float64(1_699_999_900)

// Install the v3.10.3 output batch without the later applied write. In the
// rollback case this writes alongside rows left by the first upgraded boot.
func submitT3103Partial(t *testing.T, dir, topic string, tx *transaction.Transaction, consumed *transaction.Outpoint, corrupt bool) {
	t.Helper()
	db, err := leveldb.OpenFile(filepath.Join(dir, "overlay"), nil)
	require.NoError(t, err)
	defer func() { require.NoError(t, db.Close()) }()
	beef, err := transaction.NewBeefFromTransaction(tx)
	require.NoError(t, err)
	body, err := storage.StorableBEEFBytes(beef, tx.TxID())
	require.NoError(t, err)
	if corrupt {
		body = []byte{0xff}
	}
	batch := new(leveldb.Batch)
	point := identityTPoint(tx, 0)
	putLegacyOutput(t, batch, topic, point, submitT3103Score, len(body), false)
	batch.Put(fmt.Appendf(nil, "beef3:%s", &point.Txid), body)
	if consumed != nil {
		batch.Put(fmt.Appendf(nil, "txco3:%s", &point.Txid), consumed.Bytes())
	}
	require.NoError(t, db.Write(batch, nil))
}

func putLegacyOutput(t *testing.T, batch *leveldb.Batch, topic string, point transaction.Outpoint, score float64, charge int, protected bool) {
	t.Helper()
	record, err := json.Marshal(map[string]any{
		"txid": point.Txid.String(), "index": point.Index, "topic": topic, "score": score,
		"merkleState": 0, "bytes": charge, "ovh": true,
	})
	require.NoError(t, err)
	batch.Put(fmt.Appendf(nil, "ovl3:%s:%s:%d", topic, &point.Txid, point.Index), record)
	batch.Put(fmt.Appendf(nil, "txi3:%s:%s:%d", &point.Txid, topic, point.Index), nil)
	batch.Put(fmt.Appendf(nil, "topi3:%s:%016x:%s:%d", topic, math.Float64bits(score), &point.Txid, point.Index), nil)
	batch.Put(fmt.Appendf(nil, "mst3:%s:0:%s:%d", topic, &point.Txid, point.Index), nil)
	if protected {
		batch.Put(fmt.Appendf(nil, "prot3:%s:%s:%d", topic, &point.Txid, point.Index), nil)
	}
}

func submitT3103MigrateParent(t *testing.T, dir, topic string, point transaction.Outpoint) {
	t.Helper()
	db, err := leveldb.OpenFile(filepath.Join(dir, "overlay"), nil)
	require.NoError(t, err)
	defer func() { require.NoError(t, db.Close()) }()
	legacy, err := json.Marshal(map[string]any{
		"txid": point.Txid.String(), "vout": point.Index, "topic": topic, "spent": true,
	})
	require.NoError(t, err)
	require.NoError(t, db.Put(fmt.Appendf(nil, "ovl:%s:%s:%d", topic, &point.Txid, point.Index), legacy, nil))
	stats, err := storage.Migrate(t.Context(), db, storage.MigrateOptions{})
	require.NoError(t, err)
	require.Equal(t, 1, stats.Migrated)
	require.NoError(t, db.Put(fmt.Appendf(nil, "appl3:%s:%s", topic, &point.Txid), nil, nil))
}

func submitTUpgrade(t *testing.T, subject string) error {
	submitTSetup(t)
	dir := t.TempDir()
	fixture := newIdentityTFixture(t)
	control := fixture.tx(t, 70, true)
	controlPoint := identityTPoint(control, 0)
	n := newFaultNode(t, dir, newFaultNetwork(t), true)
	reply := n.submitHTTP("/submit", control, identityTTopic)
	require.Equal(t, http.StatusOK, reply.Status, "%s", reply.Body)
	read := func(tx *transaction.Transaction) faultView {
		point := identityTPoint(tx, 0)
		return n.view([]faultQuery{identityTByPoint(t, point)}, []faultWatch{{identityTTopic, point}})
	}
	before := read(control)
	require.True(t, before.Stored[0].Applied)
	require.NoError(t, identityTExpectLookup(t, before, 1, "ER1", controlPoint.String()))
	if subject == "complete" || subject == "rollback" {
		n.restart()
		after := read(control)
		require.Equal(t, before.Stored, after.Stored, "the clean pair must survive restart")
		require.NoError(t, identityTExpectLookup(t, after, 1, "ER1", controlPoint.String()))
		for i := range after.Lookup {
			require.JSONEq(t, string(before.Lookup[i].Body), string(after.Lookup[i].Body))
		}
	}
	if subject == "complete" {
		return nil
	}

	child := fixture.tx(t, 71, true)
	var parentPoint *transaction.Outpoint
	if subject == "migrated-nil-spender" {
		parent := submitTTx(t, 1800)
		point := identityTPoint(parent, 0)
		child = submitTSpend(parent, child.Outputs[0])
		parentPoint = &point
	}
	n.close()
	if parentPoint != nil {
		submitT3103MigrateParent(t, dir, identityTTopic, *parentPoint)
	}
	submitT3103Partial(t, dir, identityTTopic, child, parentPoint, false)
	childPoint := identityTPoint(child, 0)
	store, closeStore := faultInterruptedStore(t, dir)
	partial := faultReadStored(t, store, identityTTopic, childPoint)
	if parentPoint != nil {
		parent := faultReadStored(t, store, identityTTopic, *parentPoint)
		require.True(t, parent.Found && parent.Spent && parent.Applied, "legacy migration must leave a retained spent parent")
	}
	require.True(t, partial.Found)
	require.False(t, partial.Applied, "fixture must be half-done before boot")
	closeStore()
	n.restart()
	completed := read(child)
	result := errors.Join(
		identityTExpectLookup(t, completed, 1, "ER1", childPoint.String()),
		faultCheckRule("ER9", "boot left the legacy pair without an applied marker", completed.Stored[0].Applied),
		faultCheckRule("ER9", "boot changed the legacy output score", completed.Stored[0].Found && completed.Stored[0].Score == partial.Score),
	)
	if parentPoint != nil {
		parent := n.stored(identityTTopic, *parentPoint)
		result = errors.Join(result, faultCheckRule("ER1", "the migrated spent parent did not get its consumer link",
			parent.Spent && slices.Equal(parent.ConsumedBy, []string{childPoint.String()})))
	}
	return result
}

func submitTTerminal(t *testing.T, subject string) error {
	submitTSetup(t)
	dir := t.TempDir()
	network := newFaultNetwork(t)
	submitTDeclaration(t, dir, false)
	n := newFaultNode(t, dir, network, true)
	topic, service := submitTDeclared, submitTService
	tx := submitTTx(t, 1900)
	// Check that a valid admission is indexed and advertises completion.
	require.Equal(t, http.StatusOK, n.submitHTTP("/submit", tx, topic).Status)
	submitTMarkSynced(n, topic)
	clean := submitTRead(n, service)
	require.NoError(t, submitTHasOutput(t, clean, identityTPoint(tx, 0), true, "ER4"))
	require.NoError(t, submitTClaims(clean, submitTReadReports(n), true))

	if subject == "bad-declared-event" {
		// The row is stored under a declaration that admits OP_TRUE. This
		// payload is valid BEEF but the declared extractor refuses its output.
		tx = submitTSpend(tx, submitTOutput(900, 0x00))
	} else {
		tx = submitTTx(t, 1950)
	}
	other := submitTAbandonCount(n, submitTX)
	before := submitTAbandonCount(n, topic)
	beef, err := transaction.NewBeefFromTransaction(tx)
	require.NoError(t, err)
	require.NoError(t, n.rt.anvilStore.InsertOutputs(t.Context(), topic, tx.TxID(), []uint32{0}, nil, beef, nil))
	n.close()
	if subject == "unreadable-beef" {
		db, err := leveldb.OpenFile(filepath.Join(dir, "overlay"), nil)
		require.NoError(t, err)
		require.NoError(t, db.Put(fmt.Appendf(nil, "beef3:%s", tx.TxID()), []byte{0xff}, nil))
		require.NoError(t, db.Close())
	}
	point := identityTPoint(tx, 0)
	var result error
	for _, phase := range []string{"first boot", "second boot"} {
		n.restart()
		submitTMarkSynced(n, topic)
		answers := submitTRead(n, service)
		reports := submitTReadReports(n)
		result = errors.Join(result,
			submitTClaims(answers, reports, true),
			faultCheckRule("ER4", phase+": terminal pair did not reach its applied disposition", n.stored(topic, point).Applied),
			submitTAbandonmentReports(t, reports, topic, point),
			faultCheckRule("ER4", phase+": faulted topic did not record exactly one abandonment", submitTAbandonCount(n, topic) == before+1),
			faultCheckRule("ER4", phase+": unrelated topic count changed", submitTAbandonCount(n, submitTX) == other),
		)
	}
	return result
}

func submitTAbandonCount(n *faultNode, topic string) int {
	if source, ok := any(n.rt.anvilStore).(interface{ AbandonmentCount(...string) (int, error) }); ok {
		count, err := source.AbandonmentCount(topic)
		require.NoError(n.t, err)
		return count
	}
	return 0
}

func submitTAbandonmentReports(t *testing.T, reports submitTReports, topic string, point transaction.Outpoint) error {
	t.Helper()
	var status struct {
		Warnings      []string
		OverlayHealth struct {
			Abandoned int `json:"index_completion_abandoned"`
		} `json:"overlay_health"`
	}
	var report struct {
		Results []doctor.Result
	}
	require.NoError(t, json.Unmarshal(reports.status, &status))
	require.NoError(t, json.Unmarshal(reports.doctor, &report))
	// DECISIONS.md, 2026-12-30 — S8 legacy records without stored transaction data: no warning.
	doctorCount := slices.ContainsFunc(report.Results, func(row doctor.Result) bool {
		return row.ID == "overlay.index_completion_abandoned" && row.Status == doctor.StatusWarn &&
			len(row.Fields) == 2 && row.Fields["count"] == float64(1) && row.Fields["legacy_without_beef"] == float64(0)
	})
	txid := []byte(point.Txid.String())
	return errors.Join(
		faultCheckRule("ER4", "/status did not report one anonymous abandonment", status.OverlayHealth.Abandoned == 1 &&
			slices.Contains(status.Warnings, "overlay index completion work was abandoned (1)") &&
			!bytes.Contains(reports.status, txid) && !bytes.Contains(reports.status, []byte(topic))),
		faultCheckRule("ER4", "/admin/doctor did not warn of one abandonment", doctorCount && !bytes.Contains(reports.doctor, txid)),
		faultCheckRule("ER4", "declared reindex suggestion is missing", slices.ContainsFunc(report.Results, func(row doctor.Result) bool {
			return row.ID == "overlay.declared_reindex" && row.Status == doctor.StatusWarn && row.Fields["topic"] == topic
		})),
	)
}

func TestSubmitTUndecodableOwed(t *testing.T) {
	submitTSetup(t)
	n := submitTDeclaredNode(t, false)
	tx, other := submitTTx(t, 1960), submitTTx(t, 1961)
	pair := storage.OwedPair{Topic: submitTDeclared, Txid: *tx.TxID()}
	otherPair := storage.OwedPair{Topic: submitTY, Txid: *other.TxID()}
	probe := submitTObserveAdmission(t, n, submitTService, submitTDeclared, identityTPoint(tx, 0))
	probe.admit = func(context.Context, *engine.OutputAdmittedByTopic) error { return submitTCallbackError }
	require.NotEqual(t, http.StatusOK, n.submitHTTP("/submit", tx, pair.Topic).Status)
	record, err := n.rt.anvilStore.ReadOwed(pair)
	require.NoError(t, err)
	require.NotNil(t, record)
	require.NotNil(t, record.Intent)
	beef, err := transaction.NewBeefFromTransaction(other)
	require.NoError(t, err)
	require.NoError(t, n.rt.anvilStore.InsertOutputs(t.Context(), otherPair.Topic, other.TxID(), []uint32{0}, nil, beef, nil))
	n.close()
	path := filepath.Join(n.dir, "overlay")
	db, err := leveldb.OpenFile(path, nil)
	require.NoError(t, err)
	owedKey := fmt.Appendf(nil, "owe:%s:%s", pair.Topic, &pair.Txid)
	valid, err := db.Get(owedKey, nil)
	require.NoError(t, err)
	require.Greater(t, len(valid), 1)
	require.NoError(t, db.Put(owedKey, valid[:1], nil))
	// Revision 3.2 treats an undecodable primary as terminal. The damage
	// matrix separately injects a read error and checks that debt stays owed.
	otherPrimary := fmt.Appendf(nil, "ovl3:%s:%s:0", otherPair.Topic, &otherPair.Txid)
	primary, err := db.Get(otherPrimary, nil)
	require.NoError(t, err)
	require.NoError(t, db.Put(otherPrimary, []byte{0xff}, nil))
	require.NoError(t, db.Close())

	for i := 0; i < 2; i++ {
		n.restart()
		store := n.rt.anvilStore
		require.True(t, store.BeginCompletionClaim(pair.Topic)(), "boot %d: terminal debt still holds the topic incomplete", i)
		require.True(t, store.BeginCompletionClaim()(), "boot %d: damaged primary still holds claims incomplete", i)
		require.NoError(t, submitTDeclaredReady(n), "boot %d: declared intents remain unsettled", i)
		record, err := store.ReadOwed(otherPair)
		require.NoError(t, err)
		require.Nil(t, record)
		require.Equal(t, 1, submitTAbandonCount(n, pair.Topic))
		require.Equal(t, 1, submitTAbandonCount(n, otherPair.Topic))
		require.NotContains(t, string(submitTReadReports(n).status), pair.Txid.String())
	}
	n.close()
	db, err = leveldb.OpenFile(path, nil)
	require.NoError(t, err)
	require.NoError(t, db.Put(otherPrimary, primary, nil))
	require.NoError(t, db.Close())
	n.restart()
	require.True(t, n.rt.anvilStore.BeginCompletionClaim()())
	submitTMarkSynced(n, pair.Topic)
	require.NoError(t, submitTClaims(submitTRead(n, submitTService), submitTReadReports(n), true))
	require.Equal(t, 1, submitTAbandonCount(n, pair.Topic))
	require.Equal(t, 1, submitTAbandonCount(n, otherPair.Topic))
}

func TestSubmitTBootPreservesLegacyAdmissionRows(t *testing.T) {
	submitTSetup(t)
	dir := t.TempDir()
	fixture := newIdentityTFixture(t)
	control := fixture.tx(t, 73, true)
	missing := fixture.tx(t, 74, true)
	n := newFaultNode(t, dir, newFaultNetwork(t), true)
	reply := n.submitHTTP("/submit", control, identityTTopic)
	require.Equal(t, http.StatusOK, reply.Status, "%s", reply.Body)
	rowKey := func(tx *transaction.Transaction) []byte {
		return fmt.Appendf(nil, "lk_identity:item:%s:0", tx.TxID())
	}
	n.close()
	db, err := leveldb.OpenFile(filepath.Join(dir, "overlay"), nil)
	require.NoError(t, err)
	before, err := db.Get(rowKey(control), nil)
	require.NoError(t, err)
	require.NoError(t, db.Delete(fmt.Appendf(nil, "appl3:%s:%s", identityTTopic, control.TxID()), nil))
	require.NoError(t, db.Close())
	submitT3103Partial(t, dir, identityTTopic, missing, nil, false)

	start := time.Now().UnixNano()
	n.restart()
	n.close()
	db, err = leveldb.OpenFile(filepath.Join(dir, "overlay"), nil)
	require.NoError(t, err)
	defer db.Close()
	after, err := db.Get(rowKey(control), nil)
	require.NoError(t, err)
	require.Equal(t, before, after)
	row, err := db.Get(rowKey(missing), nil)
	require.NoError(t, err)
	var admitted struct {
		At int64 `json:"admitted_at"`
	}
	require.NoError(t, json.Unmarshal(row, &admitted))
	require.GreaterOrEqual(t, admitted.At, start)
}
