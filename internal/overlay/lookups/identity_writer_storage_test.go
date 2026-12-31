package lookups

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/BSVanon/Anvil/internal/overlay/overlaytest"
	"github.com/BSVanon/Anvil/internal/overlay/provenance"
	"github.com/BSVanon/Anvil/internal/overlay/storage"
	"github.com/BSVanon/Anvil/internal/overlay/topics"
	"github.com/bsv-blockchain/go-sdk/auth/certificates"
	"github.com/bsv-blockchain/go-sdk/chainhash"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/bsv-blockchain/go-sdk/transaction/template/pushdrop"
	"github.com/bsv-blockchain/go-sdk/wallet"
	"github.com/stretchr/testify/require"
	"github.com/syndtr/goleveldb/leveldb"
	"github.com/syndtr/goleveldb/leveldb/opt"
)

const writerIdentityTopic = topics.IdentityTopicName

func writerCertificate(t *testing.T, typ string, seed byte) (*transaction.Transaction, identityRecordV2) {
	subject, _ := ec.PrivateKeyFromBytes([]byte{3})
	certifier, _ := ec.PrivateKeyFromBytes([]byte{4})
	return signedIdentityFixture(t, subject, certifier, typ, seed)
}

func signedIdentityFixture(t *testing.T, subject, certifier *ec.PrivateKey, typ string, seed byte) (*transaction.Transaction, identityRecordV2) {
	t.Helper()
	ctx := t.Context()
	sw, err := wallet.NewCompletedProtoWallet(subject)
	require.NoError(t, err)
	cw, err := wallet.NewCompletedProtoWallet(certifier)
	require.NoError(t, err)
	issuer := wallet.Counterparty{Type: wallet.CounterpartyTypeOther, Counterparty: certifier.PubKey()}
	anyone := wallet.Counterparty{Type: wallet.CounterpartyTypeAnyone}
	encrypted, err := certificates.CreateCertificateFields(ctx, sw.ProtoWallet, issuer,
		map[wallet.CertificateFieldNameUnder50Bytes]string{"handle": "Ex-Ample", "domain": "EXAMPLE.TEST"}, false, "")
	require.NoError(t, err)
	cert := &certificates.Certificate{
		Type: wallet.StringBase64(typ), SerialNumber: wallet.StringBase64(identityPlaceholder32(seed)),
		Subject: *subject.PubKey(), Certifier: *certifier.PubKey(),
		RevocationOutpoint: &transaction.Outpoint{Txid: chainhash.Hash{5}, Index: 1},
		Fields:             encrypted.CertificateFields,
	}
	require.NoError(t, cert.Sign(ctx, cw))
	keys, err := certificates.CreateKeyringForVerifier(ctx, sw.ProtoWallet, issuer, anyone, cert.Fields,
		[]wallet.CertificateFieldNameUnder50Bytes{"handle", "domain"}, encrypted.MasterKeyring, cert.SerialNumber, false, "")
	require.NoError(t, err)
	body, err := json.Marshal(certificates.NewVerifiableCertificate(cert, keys))
	require.NoError(t, err)
	pd := pushdrop.PushDrop{Wallet: sw}
	script, err := pd.Lock(ctx, [][]byte{body}, wallet.Protocol{SecurityLevel: wallet.SecurityLevelEveryApp, Protocol: "identity"},
		"1", anyone, true, true, pushdrop.LockBefore)
	require.NoError(t, err)
	tx := overlaytest.SpendingTx(t, &transaction.TransactionOutput{LockingScript: script, Satoshis: 1})
	checked, verdict := topics.CheckIdentityOutput(ctx, tx, 0)
	require.Equal(t, topics.Admit, verdict.Kind, "%+v", verdict)
	require.Equal(t, typ, checked.Type)
	return tx, identityRecordV2{
		IdentityKey: checked.Subject, CertifierKey: checked.Certifier, CertType: checked.Type,
		SerialNumber: checked.SerialNumber, RevocationOutpoint: checked.RevocationOutpoint, Fields: checked.Revealed,
	}
}

func writerBEEF(t *testing.T, tx *transaction.Transaction) (*transaction.Beef, *transaction.Outpoint) {
	t.Helper()
	beef, err := transaction.NewBeefFromTransaction(tx)
	require.NoError(t, err)
	return beef, &transaction.Outpoint{Txid: *tx.TxID()}
}

func admitWriterOutput(t *testing.T, w *identityWriter, seed byte) *transaction.Outpoint {
	t.Helper()
	tx, _ := writerCertificate(t, identityHandleType, seed)
	beef, op := writerBEEF(t, tx)
	require.NoError(t, w.store.InsertOutputs(t.Context(), writerIdentityTopic, tx.TxID(), []uint32{0}, nil, beef, nil))
	return op
}

var errIdentityWriterTestIO = errors.New("injected writer I/O failure")

type identityWriterFaultDB struct {
	*leveldb.DB
	failBatch  bool
	failHas    bool
	writes     int
	afterWrite func() error
}

func (f *identityWriterFaultDB) Write(batch *leveldb.Batch, opts *opt.WriteOptions) error {
	f.writes++
	if f.failBatch {
		return errIdentityWriterTestIO
	}
	if err := f.DB.Write(batch, opts); err != nil {
		return err
	}
	if f.afterWrite != nil {
		return f.afterWrite()
	}
	return nil
}

func (f *identityWriterFaultDB) Has(key []byte, opts *opt.ReadOptions) (bool, error) {
	if f.failHas && bytes.HasPrefix(key, []byte("prot3:")) {
		return false, errIdentityWriterTestIO
	}
	return f.DB.Has(key, opts)
}

func writerFaultDB(w *identityWriter) *identityWriterFaultDB {
	f := &identityWriterFaultDB{DB: w.db}
	// Install fault injection after checking the handle in the constructor.
	w.store = storage.NewForBoot(f)
	return f
}

func TestIdentityWriterReplayAndRevisionFence(t *testing.T) {
	w := openIdentityWriter(t, t.TempDir())
	fault := writerFaultDB(w)
	tx, rec := writerCertificate(t, identityHandleType, 10)
	beef, op := writerBEEF(t, tx)
	require.NoError(t, w.store.InsertOutputs(t.Context(), writerIdentityTopic, tx.TxID(), []uint32{0}, nil, beef, nil))
	rev := writerRevision(t, w)
	require.NoError(t, w.write(op, rec, rev, false))
	before := identityWriterRows(t, w.db)
	writes := fault.writes
	w.clock.now = func() int64 { return 200 }
	require.NoError(t, w.write(op, rec, rev, false))
	require.Equal(t, writes, fault.writes, "a replay must not issue a batch")
	require.Equal(t, before, identityWriterRows(t, w.db))
	require.EqualValues(t, 100, decodeIdentityRecord([]byte(before["lk_identity:item:"+keySuffix(op)]), keySuffix(op)).v2.AdmittedAt)

	// Rewrite the referenced transaction's BEEF after the read's revision capture.
	require.NoError(t, w.store.UpdateTransactionBEEF(t.Context(), tx.TxID(), nil))
	writes = fault.writes
	require.ErrorAs(t, w.write(op, rec, rev, false), new(*identityRevisionConflict))
	rec.Fields = map[string]string{"changed": "yes"}
	require.ErrorAs(t, w.write(op, rec, rev, false), new(*identityRevisionConflict))
	require.ErrorAs(t, w.remove(op, nil, rev, false), new(*identityRevisionConflict))
	require.Equal(t, writes, fault.writes)
	require.Equal(t, before, identityWriterRows(t, w.db))

	// Equal sequence numbers from two topics still aren't interchangeable.
	fresh := openIdentityWriter(t, t.TempDir())
	live := admitWriterOutput(t, fresh, 12)
	const otherTopic = "tm_other"
	require.NoError(t, fresh.store.InsertOutputs(t.Context(), otherTopic, &chainhash.Hash{1}, []uint32{0}, nil, nil, nil))
	before = identityWriterRows(t, fresh.db)
	other, err := fresh.store.CaptureTopicRevision(otherTopic)
	require.NoError(t, err)
	require.ErrorAs(t, fresh.write(live, rec, other, false), new(*identityRevisionConflict))
	require.Equal(t, before, identityWriterRows(t, fresh.db))
}

func TestIdentityWriterBatchFailure(t *testing.T) {
	w := openIdentityWriter(t, t.TempDir())
	fault := writerFaultDB(w)
	op := admitWriterOutput(t, w, 6)
	rec := identityRecordFixture()
	before := identityWriterRows(t, w.db)
	fault.failBatch = true
	require.ErrorIs(t, w.write(op, rec, writerRevision(t, w), false), errIdentityWriterTestIO)
	require.Equal(t, before, identityWriterRows(t, w.db))
	require.Zero(t, w.clock.value)
	fault.failBatch = false
	require.NoError(t, w.write(op, rec, writerRevision(t, w), false))
	before = identityWriterRows(t, w.db)
	fault.failBatch = true
	require.ErrorIs(t, w.remove(op, nil, writerRevision(t, w), false), errIdentityWriterTestIO)
	require.Equal(t, before, identityWriterRows(t, w.db))
}

func TestIdentityWriterEvidenceGuard(t *testing.T) {
	w := openIdentityWriter(t, t.TempDir())
	fault := writerFaultDB(w)
	op := admitWriterOutput(t, w, 7)
	require.NoError(t, w.write(op, identityRecordFixture(), writerRevision(t, w), false))
	ridKey := identityRIDPrefix + keySuffix(op)
	id, err := w.db.Get([]byte(ridKey), nil)
	require.NoError(t, err)
	rgone := identityGonePrefix + string(id)
	require.NoError(t, w.db.Put([]byte(rgone), nil, nil))
	for _, name := range []string{ridKey, identityRVOPrefix + string(id) + ":" + keySuffix(op),
		rgone, identityPendingPrefix + keySuffix(op)} {
		key := []byte(name)
		before := identityWriterRows(t, w.db)
		writes := fault.writes
		rev := writerRevision(t, w)
		batch := new(leveldb.Batch)
		batch.Put(key, nil)
		require.ErrorIs(t, w.commit(rev, batch), errIdentityWriterEvidence)
		require.ErrorIs(t, w.commitWithEvidenceCleanup(rev, batch, op, true), errIdentityWriterEvidence)
		require.ErrorIs(t, w.commitWithEvidenceCleanup(rev, batch, op, false), errIdentityWriterEvidence)
		batch.Reset()
		batch.Delete(key)
		require.ErrorIs(t, w.commit(rev, batch), errIdentityWriterEvidence)
		require.ErrorIs(t, w.commitWithEvidenceCleanup(rev, batch, op, true), errIdentityWriterEvidence)
		require.ErrorIs(t, w.commitWithEvidenceCleanup(rev, batch, op, false), errIdentityWriterEvidence)
		require.Equal(t, writes, fault.writes)
		require.Equal(t, before, identityWriterRows(t, w.db))
	}
}

func TestIdentityWriterHandleMembership(t *testing.T) {
	const exact = "XgCFdUfxEcI+3xtDjsIuSAjMl5EwzCUjsQc45ds1lC8="
	const alias = "XgCFdUfxEcI+3xtDjsIuSAjMl5EwzCUjsQc45ds1lC9="
	decoded, err := base64.StdEncoding.DecodeString(exact)
	require.NoError(t, err)
	alternate, err := base64.StdEncoding.DecodeString(alias)
	require.NoError(t, err)
	require.Equal(t, decoded, alternate)
	for _, tc := range []struct {
		name, typ string
		ingress   provenance.Ingress
		fields    map[string]string
		fail, hnd bool
	}{
		{name: "exact", typ: exact, ingress: provenance.IngressPublic, hnd: true},
		{name: "same-bytes", typ: alias, ingress: provenance.IngressPublic},
		{name: "protected", typ: exact, ingress: provenance.IngressMember},
		{name: "invalid-handle", typ: exact, ingress: provenance.IngressPublic, fields: map[string]string{"handle": "-bad", "domain": "example.test"}},
		{name: "invalid-domain", typ: exact, ingress: provenance.IngressPublic, fields: map[string]string{"handle": "good", "domain": "dotless"}},
		{name: "missing-domain", typ: exact, ingress: provenance.IngressPublic, fields: map[string]string{"handle": "good"}},
		{name: "read-error", typ: exact, ingress: provenance.IngressPublic, fail: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := openIdentityWriter(t, t.TempDir())
			fault := writerFaultDB(w)
			tx, rec := writerCertificate(t, tc.typ, 11)
			beef, op := writerBEEF(t, tx)
			ctx := provenance.WithIngress(t.Context(), tc.ingress)
			require.NoError(t, w.store.InsertOutputs(ctx, writerIdentityTopic, tx.TxID(), []uint32{0}, nil, beef, nil))
			if tc.fields != nil {
				rec.Fields = tc.fields
			}
			before := identityWriterRows(t, w.db)
			fault.failHas = tc.fail
			err := w.write(op, rec, writerRevision(t, w), false)
			if tc.fail {
				require.ErrorIs(t, err, errIdentityWriterTestIO)
				require.Equal(t, before, identityWriterRows(t, w.db))
				return
			}
			require.NoError(t, err)
			var handles []string
			for _, key := range assertIdentityServingSet(t, w, op).Keys {
				if strings.HasPrefix(key, "lk_identity:v2:hnd:") {
					handles = append(handles, key)
				}
			}
			if tc.hnd {
				digest := sha256.Sum256([]byte(rec.CertifierKey + "\x00" + exact + "\x00ex-ample\x00example.test"))
				require.Equal(t, []string{fmt.Sprintf("lk_identity:v2:hnd:%x:7fffffffffffff9b:%s", digest, keySuffix(op))}, handles)
			} else {
				require.Empty(t, handles)
			}
		})
	}
}

func TestIdentityWriterConcurrentPairs(t *testing.T) {
	w := openIdentityWriter(t, t.TempDir())
	type fixture struct {
		op  *transaction.Outpoint
		rec identityRecordV2
	}
	const pairs = 1000
	items := make([]fixture, 8)
	for i := range items {
		tx, rec := writerCertificate(t, identityHandleType, byte(i))
		beef, op := writerBEEF(t, tx)
		require.NoError(t, w.store.InsertOutputs(t.Context(), writerIdentityTopic, tx.TxID(), []uint32{0}, nil, beef, nil))
		items[i] = fixture{op, rec}
	}
	// Separate outpoints exercise storage revision changes while the pairs stay live.
	changing := make([]*transaction.Transaction, len(items))
	for i := range changing {
		changing[i], _ = writerCertificate(t, identityHandleType, byte(i+len(items)))
	}
	start := make(chan struct{})
	var workers sync.WaitGroup
	var writes, removes atomic.Int32
	errs := make(chan error, pairs+2)
	run := func(fn func() error) {
		workers.Go(func() {
			<-start
			if err := fn(); err != nil {
				errs <- err
			}
		})
	}
	mutate := func(fn func(storage.TopicRevision) error, successes *atomic.Int32) error {
		// Each changing output can advance the revision once on insert and once on spend.
		for range 2*len(changing) + 1 {
			rev, err := w.captureRevision()
			if err != nil {
				return err
			}
			err = fn(rev)
			if errors.As(err, new(*identityRevisionConflict)) {
				continue
			}
			if err == nil {
				successes.Add(1)
			}
			return err
		}
		return errors.New("identity writer kept conflicting after all possible storage mutations")
	}

	for i := range pairs {
		item := items[i%len(items)]
		run(func() error {
			if err := mutate(func(rev storage.TopicRevision) error { return w.write(item.op, item.rec, rev, false) }, &writes); err != nil {
				return err
			}
			return mutate(func(rev storage.TopicRevision) error { return w.remove(item.op, nil, rev, false) }, &removes)
		})
	}

	ctx := context.WithoutCancel(t.Context())
	inserted := make(chan *transaction.Outpoint, len(changing))
	run(func() error {
		defer close(inserted)
		for _, tx := range changing {
			beef, err := transaction.NewBeefFromTransaction(tx)
			if err != nil {
				return err
			}
			if err := w.store.InsertOutputs(ctx, writerIdentityTopic, tx.TxID(), []uint32{0}, nil, beef, nil); err != nil {
				return err
			}
			inserted <- &transaction.Outpoint{Txid: *tx.TxID()}
		}
		return nil
	})
	run(func() error {
		for op := range inserted {
			if err := w.store.MarkUTXOsAsSpent(ctx, []*transaction.Outpoint{op}, writerIdentityTopic, &chainhash.Hash{8}); err != nil {
				return err
			}
		}
		return nil
	})
	close(start)
	workers.Wait()
	close(errs)
	for err := range errs {
		require.NoError(t, err)
	}
	require.EqualValues(t, pairs, writes.Load())
	require.EqualValues(t, pairs, removes.Load())
	rows := identityWriterRows(t, w.db)
	for _, item := range items {
		assertIdentityServingSet(t, w, item.op)
	}
	for _, tx := range changing {
		op := &transaction.Outpoint{Txid: *tx.TxID()}
		assertIdentityServingSet(t, w, op)
		id := rows["lk_identity:v2:rid:"+keySuffix(op)]
		require.Len(t, id, 64)
		require.Contains(t, rows, "lk_identity:v2:rvo:"+id+":"+keySuffix(op))
		require.Contains(t, rows, "lk_identity:v2:rgone:"+id)
	}
}
