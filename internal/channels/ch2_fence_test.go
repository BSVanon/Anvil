package channels

import (
	"bytes"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"testing"

	internals "github.com/BSVanon/Anvil/internal/spv"
)

// CH2-P1: a channel whose durable write is uncertain is never pruned or
// deleted before a restart, and the poisoning is logged for the operator.
func TestPoisonedChannelSurvivesExpiryPruneAndDeleteUntilRestart(t *testing.T) {
	fixture := newChannelFixture(t, 1)
	fixture.fund()
	payer := fixture.record.PayerIdentityKey
	twin, twinBEEF := resignedDeposit(t, fixture, nil)
	var logged bytes.Buffer
	fixture.store.logger = slog.New(slog.NewTextHandler(&logged, nil))
	const syncFailure = "injected directory sync failure after rename"
	failOnce := true
	fixture.store.syncFailure = func() error {
		if failOnce {
			failOnce = false
			return errors.New(syncFailure)
		}
		return nil
	}
	if _, err := fixture.service.Reissue(fixture.ctx, fixture.channelID, payer, twinBEEF, 0); ErrorCode(err) != CodeUnavailable {
		t.Fatalf("ambiguous reissue commit = %v", err)
	}
	if !bytes.Contains(logged.Bytes(), []byte("until the node restarts")) || !bytes.Contains(logged.Bytes(), []byte("error_class=other")) {
		t.Fatalf("poisoning was not logged with a restart notice and failure class: %q", logged.String())
	}
	for _, private := range []string{fixture.channelID, fixture.record.RefundSignature, payer, syncFailure} {
		if bytes.Contains(logged.Bytes(), []byte(private)) {
			t.Fatalf("the poison log carries %q", private)
		}
	}

	// The tip passes the lock height with no restart; the payer's own retry prunes first.
	fixture.chain.height = fixture.record.RefundLockTime + 1
	if _, err := fixture.service.Reissue(fixture.ctx, fixture.channelID, payer, twinBEEF, 0); ErrorCode(err) != CodeUnavailable {
		t.Fatalf("retry after the lock height = %v, want %s", err, CodeUnavailable)
	}
	if _, err := fixture.service.Open(fixture.ctx, nextOpen(fixture.record, "48", fixture.chain.height+50)); err != nil {
		t.Fatal(err)
	}
	if err := fixture.store.Delete(fixture.channelID); ErrorCode(err) != CodeUnavailable {
		t.Fatalf("Delete of a write-poisoned record = %v, want %s", err, CodeUnavailable)
	}
	if _, exists := fixture.store.Get(fixture.channelID); !exists {
		t.Fatal("poisoned channel was pruned from memory")
	}
	raw, err := os.ReadFile(filepath.Join(fixture.store.dir, fixture.channelID+".json"))
	if err != nil {
		t.Fatalf("poisoned channel record was deleted from disk: %v", err)
	}
	reopened, err := OpenStore(filepath.Dir(fixture.store.dir))
	if err != nil {
		t.Fatal(err)
	}
	durable, _ := reopened.Get(fixture.channelID)
	if durable == nil || durable.DepositTxID != twin.TxID().String() || durable.RefundSignature == "" || !bytes.Contains(raw, []byte(durable.RefundSignature)) {
		t.Fatalf("the twin's refund signature did not survive: %+v", durable)
	}
}

// CH2-P2: a deposit that has ever confirmed is never pruned by the
// expired-awaiting rule, and a transient tx-status miss leaves an active
// channel credited; only a definite reorg moves it back to awaiting.
func TestConfirmedDepositSurvivesStatusMissAndLockHeight(t *testing.T) {
	t.Run("status miss keeps the credit", func(t *testing.T) {
		fixture := activeChannelFixture(t)
		payer := fixture.record.PayerIdentityKey
		fixture.proofs.status = nil
		fixture.proofs.beef = nil
		record, err := fixture.service.Credit(fixture.ctx, fixture.channelID)
		if err != nil || record.State != StateActive || len(record.ConfirmationBEEF) == 0 || !record.Confirmed {
			t.Fatalf("credit during a status miss = %+v, %v", record, err)
		}
		status, err := fixture.service.StatusFor(fixture.ctx, fixture.channelID, payer)
		if err != nil || status.CreditedDeposit != record.DepositValue {
			t.Fatalf("status during a status miss = %+v, %v", status, err)
		}
		fixture.chain.height = record.RefundLockTime + 1
		if _, err := fixture.service.Open(fixture.ctx, nextOpen(fixture.record, "48", fixture.chain.height+50)); err != nil {
			t.Fatal(err)
		}
		if _, exists := fixture.store.Get(fixture.channelID); !exists {
			t.Fatal("confirmed channel was pruned at the lock height")
		}
	})

	t.Run("definite reorg deactivates but never prunes", func(t *testing.T) {
		fixture := activeChannelFixture(t)
		delete(fixture.chain.roots, 90)
		if _, err := fixture.service.Credit(fixture.ctx, fixture.channelID); ErrorCode(err) != CodeNotCredited {
			t.Fatalf("credit after the deposit block left the chain = %v", err)
		}
		record, _ := fixture.store.Get(fixture.channelID)
		if record.State != StateAwaitingConfirmation || !record.Confirmed || record.LastSequence != 0 {
			t.Fatalf("reorg state = %+v", record)
		}
		fixture.chain.height = record.RefundLockTime + 1
		if _, err := fixture.service.Open(fixture.ctx, nextOpen(fixture.record, "49", fixture.chain.height+50)); err != nil {
			t.Fatal(err)
		}
		if _, exists := fixture.store.Get(fixture.channelID); !exists {
			t.Fatal("ever-confirmed channel was pruned after a reorg")
		}
		reopened, err := OpenStore(filepath.Dir(fixture.store.dir))
		if err != nil {
			t.Fatal(err)
		}
		if durable, _ := reopened.Get(fixture.channelID); durable == nil || !durable.Confirmed {
			t.Fatalf("the confirmed marker is not durable: %+v", durable)
		}
	})
}

// CH2-P5: a stored proof that no longer matches the headers at startup marks
// the channel awaiting-confirmation with the proof kept; the node boots, the
// operator can count the marked channels, and the kept proof re-credits the
// channel without any fetch once the headers match again.
func TestStartupProofMismatchMarksRecheckInsteadOfFailing(t *testing.T) {
	fixture := activeChannelFixture(t)
	payer := fixture.record.PayerIdentityKey
	reopened, err := OpenStore(filepath.Dir(fixture.store.dir))
	if err != nil {
		t.Fatal(err)
	}
	var logged bytes.Buffer
	reopened.logger = slog.New(slog.NewTextHandler(&logged, nil))
	restarted, err := NewService(fixture.ctx, fixture.service.config, reopened, fixture.nodeWallet, rejectingRootChain{height: 100}, fixture.proofs)
	if err != nil {
		t.Fatalf("startup with a proof that left the header chain = %v", err)
	}
	marked, _ := reopened.Get(fixture.channelID)
	if marked.State != StateAwaitingConfirmation || len(marked.ConfirmationBEEF) == 0 || !marked.Confirmed {
		t.Fatalf("marked record state=%s proof=%d confirmed=%v", marked.State, len(marked.ConfirmationBEEF), marked.Confirmed)
	}
	if got := restarted.RecheckPending(); got != 1 {
		t.Fatalf("RecheckPending = %d, want 1", got)
	}
	if !bytes.Contains(logged.Bytes(), []byte("channel proof no longer matches the header chain")) ||
		bytes.Contains(logged.Bytes(), []byte(fixture.channelID)) || bytes.Contains(logged.Bytes(), []byte(payer)) {
		t.Fatalf("startup recheck log = %q", logged.String())
	}
	// While the headers still disagree there is no credit and no deletion.
	if _, err := restarted.Credit(fixture.ctx, fixture.channelID); ErrorCode(err) != CodeNotCredited {
		t.Fatalf("credit on the rejecting chain = %v", err)
	}
	status, err := restarted.StatusFor(fixture.ctx, fixture.channelID, payer)
	if err != nil || status.CreditedDeposit != 0 || status.State != StateAwaitingConfirmation {
		t.Fatalf("status on the rejecting chain = %+v, %v", status, err)
	}

	// The mark is durable. A later boot on headers that hold the proof again
	// re-credits from the kept proof, with no tx-status or proof source answer.
	again, err := OpenStore(filepath.Dir(fixture.store.dir))
	if err != nil {
		t.Fatal(err)
	}
	healed, err := NewService(fixture.ctx, fixture.service.config, again, fixture.nodeWallet, fixture.chain, &testProofs{})
	if err != nil {
		t.Fatal(err)
	}
	if got := healed.RecheckPending(); got != 1 {
		t.Fatalf("RecheckPending after reboot = %d, want 1 until re-credited", got)
	}
	record, err := healed.Credit(fixture.ctx, fixture.channelID)
	if err != nil || record.State != StateActive || !record.Confirmed {
		t.Fatalf("re-credit from the kept proof = %+v, %v", record, err)
	}
	if got := healed.RecheckPending(); got != 0 {
		t.Fatalf("RecheckPending after re-credit = %d", got)
	}
}

// CH2-P6: expiry pruning never deletes a record with an accepted update, even
// one that lacks the confirmed marker; CH2's close owns such a record.
func TestExpiryPruneNeverDeletesAChannelWithAnAcceptedUpdate(t *testing.T) {
	fixture := activeChannelFixture(t)
	signature := fixture.signature(100)
	if _, err := fixture.store.Update(fixture.channelID, func(next *Record) error {
		next.State = StateAwaitingConfirmation
		next.ConfirmationBEEF = nil
		next.Confirmed = false
		next.LastSequence, next.LastAmount, next.LatestSignature = 1, 100, signature
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	fixture.chain.height = fixture.record.RefundLockTime + 1
	if _, err := fixture.service.Open(fixture.ctx, nextOpen(fixture.record, "4b", fixture.chain.height+50)); err != nil {
		t.Fatal(err)
	}
	record, exists := fixture.store.Get(fixture.channelID)
	if !exists || record.LastSequence != 1 {
		t.Fatalf("channel with an accepted update was pruned at the lock height: %+v", record)
	}
	if _, err := os.Stat(filepath.Join(fixture.store.dir, fixture.channelID+".json")); err != nil {
		t.Fatalf("record file: %v", err)
	}
}

// CH2-P7: memory holds channel metadata only; the BEEFs are read from the
// record's file on demand, and a status call that changes nothing writes nothing.
func TestStoredBEEFsStayOnDiskAndStatusWritesOnlyOnChange(t *testing.T) {
	fixture := activeChannelFixture(t)
	payer := fixture.record.PayerIdentityKey
	assertStripped := func(store *Store, when string) {
		t.Helper()
		store.mu.RLock()
		defer store.mu.RUnlock()
		for id, record := range store.records {
			if len(record.DepositBEEF) != 0 || len(record.ConfirmationBEEF) != 0 {
				t.Fatalf("%s: channel %s holds %d+%d BEEF bytes in memory", when, id, len(record.DepositBEEF), len(record.ConfirmationBEEF))
			}
		}
	}
	assertStripped(fixture.store, "after credit")
	full, _ := fixture.store.Get(fixture.channelID)
	if !bytes.Equal(full.DepositBEEF, fixture.fundBEEF) || len(full.ConfirmationBEEF) == 0 {
		t.Fatal("Get did not load the BEEFs from disk")
	}
	reopened, err := OpenStore(filepath.Dir(fixture.store.dir))
	if err != nil {
		t.Fatal(err)
	}
	assertStripped(reopened, "after reload")
	durable, _ := reopened.Get(fixture.channelID)
	if !bytes.Equal(durable.DepositBEEF, fixture.fundBEEF) || !bytes.Equal(durable.ConfirmationBEEF, full.ConfirmationBEEF) {
		t.Fatal("reloaded Get did not load the BEEFs from disk")
	}
	updated, err := fixture.store.Update(fixture.channelID, func(next *Record) error {
		if len(next.DepositBEEF) == 0 || len(next.ConfirmationBEEF) == 0 {
			return errors.New("update saw no BEEFs")
		}
		return nil
	})
	if err != nil || !bytes.Equal(updated.DepositBEEF, fixture.fundBEEF) {
		t.Fatalf("update round trip = %+v, %v", updated, err)
	}
	assertStripped(fixture.store, "after update")

	writes := 0
	fixture.store.writeFailure = func() error { writes++; return nil }
	for range 3 {
		status, err := fixture.service.StatusFor(fixture.ctx, fixture.channelID, payer)
		if err != nil || status.CreditedDeposit != full.DepositValue {
			t.Fatalf("status = %+v, %v", status, err)
		}
	}
	if writes != 0 {
		t.Fatalf("unchanged active status wrote %d times", writes)
	}

	pending := newChannelFixture(t, 1)
	pending.fund()
	pendingWrites := 0
	pending.store.writeFailure = func() error { pendingWrites++; return nil }
	for range 2 {
		status, err := pending.service.StatusFor(pending.ctx, pending.channelID, pending.record.PayerIdentityKey)
		if err != nil || status.State != StateAwaitingConfirmation {
			t.Fatalf("pending status = %+v, %v", status, err)
		}
	}
	if pendingWrites != 0 {
		t.Fatalf("unchanged awaiting status wrote %d times", pendingWrites)
	}
	pending.proofs.status = &internals.TxStatusResult{Found: true, Mined: true, BlockHeight: 90}
	if status, err := pending.service.StatusFor(pending.ctx, pending.channelID, pending.record.PayerIdentityKey); err != nil || status.State != StateActive {
		t.Fatalf("activating status = %+v, %v", status, err)
	}
	if pendingWrites != 1 {
		t.Fatalf("activation wrote %d times, want 1", pendingWrites)
	}
	assertStripped(pending.store, "after activation")
}

// CH2 nit 1: an identical fund resend checks the poisoned mark first. A
// channel whose activation write became uncertain answers nothing, not even
// the replay, until the node restarts.
func TestIdenticalFundResendChecksThePoisonedMark(t *testing.T) {
	fixture := newChannelFixture(t, 1)
	fixture.fund()
	payer := fixture.record.PayerIdentityKey
	fixture.proofs.status = &internals.TxStatusResult{Found: true, Mined: true, BlockHeight: 90}
	fixture.store.syncFailure = func() error { return errors.New("injected sync failure") }
	if _, err := fixture.service.Credit(fixture.ctx, fixture.channelID); ErrorCode(err) != CodeUnavailable {
		t.Fatalf("activation with an uncertain write = %v", err)
	}
	fixture.store.syncFailure = nil
	if _, err := fixture.service.Fund(fixture.ctx, fixture.channelID, payer, fixture.fundBEEF); ErrorCode(err) != CodeUnavailable {
		t.Fatalf("identical fund resend on a poisoned channel = %v, want %s", err, CodeUnavailable)
	}
}

// CH2 nit 2: Open's existence check and Authorize read channel metadata only;
// neither touches the record's file, so neither can poison the channel.
func TestOpenAndAuthorizeUseMetadataOnly(t *testing.T) {
	fixture := newChannelFixture(t, 1)
	fixture.fund()
	payer := fixture.record.PayerIdentityKey
	if err := os.Remove(filepath.Join(fixture.store.dir, fixture.channelID+".json")); err != nil {
		t.Fatal(err)
	}
	if err := fixture.service.Authorize(fixture.channelID, payer); err != nil {
		t.Fatalf("authorize = %v", err)
	}
	if err := fixture.service.Authorize(fixture.channelID, fixture.nodeID.ToDERHex()); ErrorCode(err) != CodeUnknownChannel {
		t.Fatalf("authorize for another identity = %v", err)
	}
	request := nextOpen(fixture.record, "31", 150)
	request.ChannelID = fixture.channelID
	if _, err := fixture.service.Open(fixture.ctx, request); ErrorCode(err) != CodeExists {
		t.Fatalf("open of an existing channel = %v, want %s", err, CodeExists)
	}
	if fixture.store.IsUnavailable(fixture.channelID) {
		t.Fatal("a metadata-only check read the record file and poisoned the channel")
	}
}

// CH2-P4: the replay answers of reissue. A reissue that names the deposit
// output the channel already holds is answered 200 with the stored refund
// signature, signing and writing nothing: for the committed twin while the
// channel is awaiting confirmation again, and for the original deposit.
func TestReissueReplayAnswersStoredSignatureForCommittedTwinAndOriginalDeposit(t *testing.T) {
	t.Run("committed twin while awaiting confirmation", func(t *testing.T) {
		fixture := newChannelFixture(t, 1)
		fixture.fund()
		payer := fixture.record.PayerIdentityKey
		_, twinBEEF := resignedDeposit(t, fixture, nil)
		first, err := fixture.service.Reissue(fixture.ctx, fixture.channelID, payer, twinBEEF, 0)
		if err != nil {
			t.Fatal(err)
		}
		// The twin's block leaves the chain: the channel is awaiting confirmation again.
		delete(fixture.chain.roots, 91)
		if _, err := fixture.service.Credit(fixture.ctx, fixture.channelID); ErrorCode(err) != CodeNotCredited {
			t.Fatalf("credit after the twin block left the chain = %v", err)
		}
		before, _ := fixture.store.Get(fixture.channelID)
		if before.State != StateAwaitingConfirmation {
			t.Fatalf("state = %s", before.State)
		}
		again, err := fixture.service.Reissue(fixture.ctx, fixture.channelID, payer, twinBEEF, 0)
		if err != nil || again.RefundSig != first.RefundSig || again.RefundSig != before.RefundSignature {
			t.Fatalf("replayed twin reissue = %+v, %v (want the stored signature %s)", again, err, before.RefundSignature)
		}
		after, _ := fixture.store.Get(fixture.channelID)
		if after.State != before.State || after.DepositTxID != before.DepositTxID || after.RefundSignature != before.RefundSignature {
			t.Fatalf("replay changed the record: %+v", after)
		}
		if _, err := fixture.service.Reissue(fixture.ctx, fixture.channelID, payer, twinBEEF, 1); ErrorCode(err) != CodeReissueRefused {
			t.Fatalf("another output of the committed twin = %v, want %s", err, CodeReissueRefused)
		}
	})

	t.Run("original deposit", func(t *testing.T) {
		for _, credited := range []bool{false, true} {
			fixture := newChannelFixture(t, 1)
			fixture.fund()
			if credited {
				fixture.proofs.status = &internals.TxStatusResult{Found: true, Mined: true, BlockHeight: 90}
				if _, err := fixture.service.Credit(fixture.ctx, fixture.channelID); err != nil {
					t.Fatal(err)
				}
			}
			before, _ := fixture.store.Get(fixture.channelID)
			response, err := fixture.service.Reissue(fixture.ctx, fixture.channelID, before.PayerIdentityKey, before.DepositBEEF, before.DepositVout)
			if err != nil || response.RefundSig != before.RefundSignature {
				t.Fatalf("credited=%v: reissue of the original deposit = %+v, %v", credited, response, err)
			}
			after, _ := fixture.store.Get(fixture.channelID)
			if after.State != before.State || after.DepositTxID != before.DepositTxID || after.RefundSignature != before.RefundSignature {
				t.Fatalf("credited=%v: replay changed the record: %+v", credited, after)
			}
		}
	})

	t.Run("refused once an update is accepted", func(t *testing.T) {
		fixture := activeChannelFixture(t)
		if _, err := fixture.service.AcceptUpdate(fixture.ctx, Update{ChannelID: fixture.channelID, Sequence: 1, Amount: 100, Signature: fixture.signature(100)}); err != nil {
			t.Fatal(err)
		}
		record, _ := fixture.store.Get(fixture.channelID)
		if _, err := fixture.service.Reissue(fixture.ctx, fixture.channelID, record.PayerIdentityKey, record.DepositBEEF, record.DepositVout); ErrorCode(err) != CodeReissueRefused {
			t.Fatalf("reissue after an update = %v, want %s", err, CodeReissueRefused)
		}
	})
}
