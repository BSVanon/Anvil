package channels

import (
	"bytes"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"testing"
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
	failOnce := true
	fixture.store.syncFailure = func() error {
		if failOnce {
			failOnce = false
			return errors.New("injected directory sync failure after rename")
		}
		return nil
	}
	if _, err := fixture.service.Reissue(fixture.ctx, fixture.channelID, payer, twinBEEF, 0); ErrorCode(err) != CodeUnavailable {
		t.Fatalf("ambiguous reissue commit = %v", err)
	}
	if !bytes.Contains(logged.Bytes(), []byte("restart")) || !bytes.Contains(logged.Bytes(), []byte(fixture.channelID)) {
		t.Fatalf("poisoning was not logged with the channel id and a restart notice: %q", logged.String())
	}
	if bytes.Contains(logged.Bytes(), []byte(fixture.record.RefundSignature)) || bytes.Contains(logged.Bytes(), []byte(payer)) {
		t.Fatal("the poison log carries a signature or the payer identity")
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
