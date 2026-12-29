package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/BSVanon/Anvil/internal/doctor"
	"github.com/BSVanon/Anvil/internal/overlay/storage"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/stretchr/testify/require"
	"github.com/syndtr/goleveldb/leveldb"
)

const submitT3103Score = float64(1_699_999_900)

// Install the v3.10.3 output batch without the later applied write. In the
// rollback case this writes alongside rows left by the first upgraded boot.
func submitT3103Partial(t *testing.T, dir, topic string, tx *transaction.Transaction, consumed *transaction.Outpoint, corrupt bool) {
	t.Helper()
	point := identityTPoint(tx, 0)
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
	record, err := json.Marshal(map[string]any{
		"txid": tx.TxID().String(), "index": 0, "topic": topic, "score": submitT3103Score,
		"merkleState": 0, "bytes": len(body), "ovh": true,
	})
	require.NoError(t, err)
	batch := new(leveldb.Batch)
	batch.Put(fmt.Appendf(nil, "ovl3:%s:%s:0", topic, &point.Txid), record)
	batch.Put(fmt.Appendf(nil, "txi3:%s:%s:0", &point.Txid, topic), nil)
	batch.Put(fmt.Appendf(nil, "topi3:%s:%016x:%s:0", topic, math.Float64bits(submitT3103Score), &point.Txid), nil)
	batch.Put(fmt.Appendf(nil, "mst3:%s:0:%s:0", topic, &point.Txid), nil)
	batch.Put(fmt.Appendf(nil, "beef3:%s", &point.Txid), body)
	if consumed != nil {
		batch.Put(fmt.Appendf(nil, "txco3:%s", &point.Txid), consumed.Bytes())
	}
	require.NoError(t, db.Write(batch, nil))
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

	n.close()
	if subject == "bad-declared-event" {
		// The row is stored under a declaration that admits OP_TRUE. This
		// payload is valid BEEF but the declared extractor refuses its output.
		tx = submitTSpend(tx, submitTOutput(900, 0x00))
	} else {
		tx = submitTTx(t, 1950)
	}
	submitT3103Partial(t, dir, topic, tx, nil, subject == "unreadable-beef")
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
			submitTAbandonmentReports(t, reports, point),
		)
	}
	return result
}

var submitTOneAbandonment = regexp.MustCompile(`\b1\b`)

func submitTAbandonmentReports(t *testing.T, reports submitTReports, point transaction.Outpoint) error {
	t.Helper()
	var status struct {
		Warnings []string
	}
	var report struct {
		Results []doctor.Result
	}
	require.NoError(t, json.Unmarshal(reports.status, &status))
	require.NoError(t, json.Unmarshal(reports.doctor, &report))
	abandoned := func(text string) bool { return strings.Contains(strings.ToLower(text), "abandon") }
	statusCount := slices.ContainsFunc(status.Warnings, func(warning string) bool {
		return abandoned(warning) && submitTOneAbandonment.MatchString(warning)
	})
	doctorCount := slices.ContainsFunc(report.Results, func(row doctor.Result) bool {
		if row.Status != doctor.StatusWarn || !abandoned(row.ID+" "+string(row.Code)+" "+row.Summary) {
			return false
		}
		count, hasCount := row.Fields["count"]
		if hasCount {
			return count == float64(1)
		}
		return submitTOneAbandonment.MatchString(row.Summary)
	})
	txid := []byte(point.Txid.String())
	return errors.Join(
		faultCheckRule("ER4", "/status did not warn of one abandonment", statusCount && !bytes.Contains(reports.status, txid)),
		faultCheckRule("ER4", "/admin/doctor did not warn of one abandonment", doctorCount && !bytes.Contains(reports.doctor, txid)),
	)
}
