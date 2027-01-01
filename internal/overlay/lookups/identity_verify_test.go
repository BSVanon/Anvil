package lookups

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/overlay/topics"
	"github.com/bsv-blockchain/go-sdk/chainhash"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/stretchr/testify/require"
	"github.com/syndtr/goleveldb/leveldb"
)

func TestIdentityVerifyBEEFRevision(t *testing.T) {
	for _, conflicts := range []int{1, 4} {
		t.Run(fmt.Sprint(conflicts), func(t *testing.T) {
			f := NewIdentityServeFixture(t)
			f.BootLookup(t)
			tx, subject, certifier := IdentityServeCertificate(t, 128)
			op := f.Admit(t, tx, false)
			f.LegacyRows(t, op, subject, certifier, false)
			calls := 0
			err := f.Service.runIdentityPass(t.Context(), func(ctx context.Context, stored *transaction.Transaction, vout uint32) (*topics.CheckedIdentity, topics.Verdict) {
				calls++
				if calls <= conflicts {
					isTxid := true
					proof := transaction.NewMerklePath(uint32(200+calls), [][]*transaction.PathElement{{{Hash: &op.Txid, Txid: &isTxid}}})
					tx.MerklePath = proof
					beef, _ := writerBEEF(t, tx)
					require.NoError(t, f.Store.UpdateTransactionBEEF(ctx, &op.Txid, beef))
				} else {
					require.EqualValues(t, 201, stored.MerklePath.BlockHeight)
				}
				return topics.CheckIdentityOutput(ctx, stored, vout)
			}, f.Service.conversion.life.Snapshot().Epoch, true)
			status := f.Service.IdentityIndexStatus()
			if conflicts == 4 {
				var conflict *identityRevisionConflict
				require.ErrorAs(t, err, &conflict)
				require.Equal(t, 4, calls)
				require.Equal(t, 1, status.Conflicts)
				require.Equal(t, "incomplete", status.Outcome)
				require.Zero(t, status.Converted)
			} else {
				require.NoError(t, err)
				require.Equal(t, 2, calls)
				require.Equal(t, 1, status.Converted)
				require.Zero(t, status.Conflicts)
			}
		})
	}
}

func TestIdentityVerifySpendRace(t *testing.T) {
	f := NewIdentityServeFixture(t)
	f.BootLookup(t)
	certifier, _ := ec.PrivateKeyFromBytes([]byte{4})
	for i := range 1000 {
		subject, _ := ec.PrivateKeyFromBytes([]byte{byte(i/256 + 5)})
		tx, rec := signedIdentityFixture(t, subject, certifier, identityHandleType, byte(i))
		op := f.Admit(t, tx, false)
		f.LegacyRows(t, op, rec.IdentityKey, rec.CertifierKey, false)
		checked := make(chan struct{})
		release := make(chan struct{})
		done := make(chan error, 1)
		go func() {
			_, err := f.Service.verifyIdentityPrimary(t.Context(), op, false, false, false,
				func(ctx context.Context, stored *transaction.Transaction, vout uint32) (*topics.CheckedIdentity, topics.Verdict) {
					record, verdict := topics.CheckIdentityOutput(ctx, stored, vout)
					close(checked)
					<-release
					return record, verdict
				})
			done <- err
		}()
		select {
		case <-checked:
		case <-time.After(5 * time.Second):
			close(release)
			t.Fatal("verify did not reach the checked record")
		}
		err := f.Store.MarkUTXOsAsSpent(t.Context(), []*transaction.Outpoint{op}, writerIdentityTopic, &chainhash.Hash{9})
		if err == nil {
			err = f.Service.OutputNoLongerRetainedInHistory(t.Context(), op, writerIdentityTopic)
		}
		close(release)
		require.NoError(t, err)
		require.NoError(t, <-done)
		_, err = f.DB.Get([]byte(identityItemPrefix+keySuffix(op)), nil)
		require.ErrorIs(t, err, leveldb.ErrNotFound, "the pass restored spent item %d", i)
	}
}

func TestIdentityVerifyStalledReadAndCancel(t *testing.T) {
	f := NewIdentityServeFixture(t)
	f.BootLookup(t)
	tx, subject, certifier := IdentityServeCertificate(t, 129)
	op := f.Admit(t, tx, false)
	f.LegacyRows(t, op, subject, certifier, false)
	entered, release := make(chan struct{}), make(chan struct{})
	f.Service.conversion.readTransaction = func(id *chainhash.Hash) (*transaction.Transaction, error) {
		if *id == op.Txid {
			close(entered)
			<-release
		}
		return f.Store.CompletionTransaction(id)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	result := make(chan error, 1)
	go func() {
		result <- f.Service.runIdentityPass(ctx, topics.CheckIdentityOutput, f.Service.conversion.life.Snapshot().Epoch, true)
	}()
	defer func() {
		close(release)
		require.ErrorIs(t, <-result, context.Canceled)
		status := f.Service.IdentityIndexStatus()
		require.Equal(t, "incomplete", status.Outcome)
		require.Zero(t, status.Converted)
	}()
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("verify did not reach the stored transaction read")
	}
	admission := make(chan error, 1)
	event, _ := identityEventPayload(t, tx)
	go func() { admission <- f.Service.OutputAdmittedByTopic(t.Context(), event) }()
	select {
	case err := <-admission:
		require.NoError(t, err)
		require.Equal(t, identityRecordRules, writerRecord(t, f.Service.writer, op).Rules)
	case <-time.After(5 * time.Second):
		t.Error("admission waited on a stalled verification read")
	}
	cancel()
}

func TestIdentityVerifyAdmissionRevision(t *testing.T) {
	f := NewIdentityServeFixture(t)
	f.BootLookup(t)
	tx, subject, certifier := IdentityServeCertificate(t, 130)
	op := f.Admit(t, tx, false)
	f.LegacyRows(t, op, subject, certifier, false)
	incoming, _, _ := IdentityServeCertificate(t, 131)
	var admitted *transaction.Outpoint
	require.NoError(t, f.Service.runIdentityPass(t.Context(),
		func(ctx context.Context, stored *transaction.Transaction, vout uint32) (*topics.CheckedIdentity, topics.Verdict) {
			if admitted == nil {
				admitted = f.Admit(t, incoming, false)
			}
			return topics.CheckIdentityOutput(ctx, stored, vout)
		}, f.Service.conversion.life.Snapshot().Epoch, true))
	if admitted == nil {
		t.Fatal("admission did not overlap the pass")
	}
	require.Equal(t, identityRecordRules, writerRecord(t, f.Service.writer, admitted).Rules)
	require.Equal(t, identityRecordRules, writerRecord(t, f.Service.writer, op).Rules)
}
