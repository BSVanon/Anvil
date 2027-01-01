package lookups

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/BSVanon/Anvil/internal/overlay/overlaytest"
	"github.com/BSVanon/Anvil/internal/overlay/provenance"
	"github.com/BSVanon/Anvil/internal/overlay/storage"
	"github.com/BSVanon/Anvil/internal/overlay/topics"
	"github.com/bsv-blockchain/go-sdk/overlay/lookup"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/stretchr/testify/require"
	"github.com/syndtr/goleveldb/leveldb"
)

type IdentityServeFixture struct {
	Service *IdentityLookupService
	DB      *leveldb.DB
	Store   *storage.Storage
}

func NewIdentityServeFixture(t *testing.T) IdentityServeFixture {
	s := newIdentityLookup(t)
	return IdentityServeFixture{s, s.db, s.writer.store}
}

func IdentityServeCertificate(t *testing.T, seed byte) (*transaction.Transaction, string, string) {
	t.Helper()
	tx, rec := writerCertificate(t, identityHandleType, seed)
	return tx, rec.IdentityKey, rec.CertifierKey
}

func IdentityServeCopy(t *testing.T, src *transaction.Transaction, satoshis uint64) *transaction.Transaction {
	t.Helper()
	out := *src.Outputs[0]
	out.Satoshis = satoshis
	return overlaytest.SpendingTx(t, &out)
}

func (f IdentityServeFixture) Admit(t *testing.T, tx *transaction.Transaction, protected bool) *transaction.Outpoint {
	t.Helper()
	beef, op := writerBEEF(t, tx)
	ctx := t.Context()
	if protected {
		ctx = provenance.WithIngress(ctx, provenance.IngressMember)
	}
	require.NoError(t, f.Store.InsertOutputs(ctx, writerIdentityTopic, &op.Txid, []uint32{0}, nil, beef, nil))
	event, _ := identityEventPayload(t, tx)
	require.NoError(t, f.Service.OutputAdmittedByTopic(t.Context(), event))
	return op
}

func (f IdentityServeFixture) Withhold(t *testing.T, op *transaction.Outpoint) {
	t.Helper()
	w := f.Service.writer
	require.NoError(t, w.withhold(op, identityRevelationRevoked, true, writerRevision(t, w)))
}

func (f IdentityServeFixture) WithholdMark(t *testing.T, op *transaction.Outpoint, body string) {
	t.Helper()
	putIdentityEventRow(t, f.DB, identityWithheldPrefix+keySuffix(op), []byte(body))
}

func (f IdentityServeFixture) LegacyRows(t *testing.T, op *transaction.Outpoint, subject, certifier string, withRows bool) {
	t.Helper()
	body, err := json.Marshal(identityRecord{IdentityKey: subject, CertifierKey: certifier, AdmittedAt: 1})
	require.NoError(t, err)
	putIdentityEventRow(t, f.DB, identityItemPrefix+keySuffix(op), body)
	if withRows {
		rows := make(identityKeySet)
		rows.addV1(op, subject, certifier)
		for key := range rows {
			putIdentityEventRow(t, f.DB, key, nil)
		}
	}
}

func (f IdentityServeFixture) BootLookup(t *testing.T) {
	t.Helper()
	bootIdentityLookup(t, f.Service)
}

func (f IdentityServeFixture) ConvertLookup(t *testing.T, duringCheck func()) {
	t.Helper()
	require.NoError(t, f.Service.runIdentityConversion(t.Context(),
		func(ctx context.Context, tx *transaction.Transaction, vout uint32) (*topics.CheckedIdentity, topics.Verdict) {
			duringCheck()
			return topics.CheckIdentityOutput(ctx, tx, vout)
		}))
}

func (f IdentityServeFixture) SelectIdentity(ctx context.Context, question *lookup.LookupQuestion) (*lookup.LookupAnswer, error) {
	return f.Service.selectIdentity(ctx, question)
}

func (f IdentityServeFixture) CloseEvidenceLatch() { f.Service.evidencePass.outcome.Store(nil) }

func (f IdentityServeFixture) ObserveSnapshots(t *testing.T, opened func()) {
	t.Helper()
	snapshot := f.Service.snapshot
	t.Cleanup(func() { f.Service.snapshot = snapshot })
	f.Service.snapshot = func() (identitySnapshot, error) {
		view, err := snapshot()
		opened()
		return view, err
	}
}
