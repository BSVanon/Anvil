package storage_test

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"math"
	"path/filepath"
	"sync"
	"testing"
	"time"

	_ "github.com/BSVanon/Anvil/internal/overlay/lookups"
	"github.com/BSVanon/Anvil/internal/overlay/overlaytest"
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

const identityTopic = topics.IdentityTopicName
const identityPrefix = "lk_identity:v2:"

func evidenceCertificate(t *testing.T, seed byte) *transaction.Transaction {
	t.Helper()
	ctx := t.Context()
	subject, _ := ec.PrivateKeyFromBytes([]byte{1})
	certifier, _ := ec.PrivateKeyFromBytes([]byte{2})
	sw, err := wallet.NewCompletedProtoWallet(subject)
	require.NoError(t, err)
	cw, err := wallet.NewCompletedProtoWallet(certifier)
	require.NoError(t, err)
	issuer := wallet.Counterparty{Type: wallet.CounterpartyTypeOther, Counterparty: certifier.PubKey()}
	anyone := wallet.Counterparty{Type: wallet.CounterpartyTypeAnyone}
	encrypted, err := certificates.CreateCertificateFields(ctx, sw.ProtoWallet, issuer,
		map[wallet.CertificateFieldNameUnder50Bytes]string{"display": "Example"}, false, "")
	require.NoError(t, err)
	cert := &certificates.Certificate{
		Type:         wallet.StringBase64(base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{9}, 32))),
		SerialNumber: wallet.StringBase64(base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{seed}, 32))),
		Subject:      *subject.PubKey(), Certifier: *certifier.PubKey(),
		RevocationOutpoint: &transaction.Outpoint{Txid: chainhash.Hash{3}, Index: 7},
		Fields:             encrypted.CertificateFields,
	}
	require.NoError(t, cert.Sign(ctx, cw))
	keys, err := certificates.CreateKeyringForVerifier(ctx, sw.ProtoWallet, issuer, anyone,
		cert.Fields, []wallet.CertificateFieldNameUnder50Bytes{"display"}, encrypted.MasterKeyring, cert.SerialNumber, false, "")
	require.NoError(t, err)
	body, err := json.Marshal(certificates.NewVerifiableCertificate(cert, keys))
	require.NoError(t, err)
	pd := pushdrop.PushDrop{Wallet: sw}
	script, err := pd.Lock(ctx, [][]byte{body}, wallet.Protocol{SecurityLevel: wallet.SecurityLevelEveryApp, Protocol: "identity"},
		"1", anyone, true, true, pushdrop.LockBefore)
	require.NoError(t, err)
	tx := overlaytest.SpendingTx(t, &transaction.TransactionOutput{LockingScript: script, Satoshis: 1})
	_, verdict := topics.CheckIdentityOutput(ctx, tx, 0)
	require.Equal(t, topics.Admit, verdict.Kind, "%+v", verdict)
	return tx
}

func evidenceBEEF(t *testing.T, tx *transaction.Transaction) (*transaction.Beef, *transaction.Outpoint) {
	t.Helper()
	beef, err := transaction.NewBeefFromTransaction(tx)
	require.NoError(t, err)
	return beef, &transaction.Outpoint{Txid: *tx.TxID()}
}

func readEvidenceRows(t *testing.T, db *leveldb.DB) map[string]string {
	t.Helper()
	rows := make(map[string]string)
	iter := db.NewIterator(nil, nil)
	defer iter.Release()
	for iter.Next() {
		rows[string(iter.Key())] = string(iter.Value())
	}
	require.NoError(t, iter.Error())
	return rows
}

func evidenceRID(t *testing.T, db *leveldb.DB, op *transaction.Outpoint) string {
	t.Helper()
	suffix := op.Txid.String() + ":0"
	id, err := db.Get([]byte(identityPrefix+"rid:"+suffix), nil)
	require.NoError(t, err)
	require.Regexp(t, "^[0-9a-f]{64}$", string(id))
	value, err := db.Get([]byte(identityPrefix+"rvo:"+string(id)+":"+suffix), nil)
	require.NoError(t, err)
	require.Empty(t, value)
	return string(id)
}

var errEvidenceIO = errors.New("injected evidence I/O failure")

type evidenceDB struct {
	*leveldb.DB
	failedRead          []byte
	rejectSpend         bool
	goneInRejectedBatch bool
}

func (db *evidenceDB) Get(key []byte, opts *opt.ReadOptions) ([]byte, error) {
	if bytes.Equal(key, db.failedRead) {
		return nil, errEvidenceIO
	}
	return db.DB.Get(key, opts)
}

func (db *evidenceDB) Has(key []byte, opts *opt.ReadOptions) (bool, error) {
	if bytes.Equal(key, db.failedRead) {
		return false, errEvidenceIO
	}
	return db.DB.Has(key, opts)
}

func (db *evidenceDB) Write(batch *leveldb.Batch, opts *opt.WriteOptions) error {
	if db.rejectSpend && bytes.Contains(batch.Dump(), []byte(`"spent":true`)) {
		db.goneInRejectedBatch = bytes.Contains(batch.Dump(), []byte(identityPrefix+"rgone:"))
		return errEvidenceIO
	}
	return db.DB.Write(batch, opts)
}

func TestIdentityEvidenceAtomicInsert(t *testing.T) {
	db, err := leveldb.OpenFile(filepath.Join(t.TempDir(), "db"), nil)
	require.NoError(t, err)
	defer db.Close()
	store := storage.New(db)
	beef, op := evidenceBEEF(t, evidenceCertificate(t, 1))
	insert := func() error {
		return store.InsertOutputs(t.Context(), identityTopic, &op.Txid, []uint32{0}, nil, beef, nil)
	}
	before := readEvidenceRows(t, db)
	store.SetBatchAnnotatorErrorForTest(func() error { return errEvidenceIO })
	require.ErrorIs(t, insert(), errEvidenceIO)
	require.Equal(t, before, readEvidenceRows(t, db))
	require.Zero(t, store.OwedCount(identityTopic))
	store.SetBatchAnnotatorErrorForTest(nil)
	require.NoError(t, insert())
	evidenceRID(t, db, op)
}

func TestIdentityEvidenceAtomicSpend(t *testing.T) {
	path := filepath.Join(t.TempDir(), "db")
	db, err := leveldb.OpenFile(path, nil)
	require.NoError(t, err)
	defer func() { _ = db.Close() }()
	faults := &evidenceDB{DB: db}
	store := storage.NewForBoot(faults)
	ctx := t.Context()
	tx := evidenceCertificate(t, 2)
	beef, op := evidenceBEEF(t, tx)
	require.NoError(t, store.InsertOutputs(ctx, identityTopic, &op.Txid, []uint32{0}, nil, beef, nil))
	id := evidenceRID(t, db, op)
	gone := []byte(identityPrefix + "rgone:" + id)
	spender := &chainhash.Hash{5}
	mark := func(point *transaction.Outpoint) error {
		return store.MarkUTXOsAsSpent(ctx, []*transaction.Outpoint{point}, identityTopic, spender)
	}
	before := readEvidenceRows(t, db)
	faults.rejectSpend = true
	require.ErrorIs(t, mark(op), errEvidenceIO)
	require.True(t, faults.goneInRejectedBatch)
	require.Equal(t, before, readEvidenceRows(t, db))
	faults.rejectSpend = false
	require.NoError(t, mark(op))
	require.NoError(t, db.Close())
	db, err = leveldb.OpenFile(path, nil)
	require.NoError(t, err)
	store = storage.New(db)
	state, err := store.OutputState(identityTopic, op)
	require.NoError(t, err)
	require.Equal(t, storage.OutputSpent, state)
	value, err := db.Get(gone, nil)
	require.NoError(t, err)
	var row struct {
		At   int64
		Txid string
		Vout uint32
	}
	require.NoError(t, json.Unmarshal(value, &row))
	require.Positive(t, row.At)
	require.Equal(t, op.Txid.String(), row.Txid)
	require.Equal(t, op.Index, row.Vout)
	after := readEvidenceRows(t, db)
	require.NoError(t, mark(op))
	require.Equal(t, after, readEvidenceRows(t, db))
	sibling := overlaytest.SpendingTx(t, tx.Outputs[0])
	sibling.LockTime = 1
	siblingBEEF, siblingOp := evidenceBEEF(t, sibling)
	require.NoError(t, store.InsertOutputs(ctx, identityTopic, &siblingOp.Txid, []uint32{0}, nil, siblingBEEF, nil))
	require.Equal(t, id, evidenceRID(t, db, siblingOp))
	require.NoError(t, mark(siblingOp))
	repeated, err := db.Get(gone, nil)
	require.NoError(t, err)
	require.Equal(t, value, repeated)
}

func TestIdentityEvidenceSequenceRepair(t *testing.T) {
	const otherTopic = "tm_test_sequence_peer"
	const replacement = uint64(1<<63 | 7)
	for name, bad := range map[string][]byte{
		"malformed": {0x01},
		"exhausted": binary.BigEndian.AppendUint64(nil, math.MaxUint64),
	} {
		for _, mutation := range []string{"insert", "spend", "peer spend"} {
			t.Run(name+"/"+mutation, func(t *testing.T) {
				db, err := leveldb.OpenFile(filepath.Join(t.TempDir(), "db"), nil)
				require.NoError(t, err)
				defer db.Close()
				faults := &evidenceDB{DB: db}
				store := storage.NewForBoot(faults)
				ctx := t.Context()
				beef, op := evidenceBEEF(t, evidenceCertificate(t, 7))
				insert := func(topic string) error {
					return store.InsertOutputs(ctx, topic, &op.Txid, []uint32{0}, nil, beef, nil)
				}
				require.NoError(t, insert(otherTopic))
				if mutation != "insert" {
					require.NoError(t, insert(identityTopic))
				}
				captured, err := store.CaptureTopicRevision(identityTopic)
				require.NoError(t, err)
				otherSeq, err := store.TopicSequence(otherTopic)
				require.NoError(t, err)
				key := []byte("seq:" + identityTopic)
				require.NoError(t, db.Put(key, bad, nil))
				draw := binary.BigEndian.AppendUint64(nil, replacement&^(1<<63))
				store.SetTopicSequenceRandomForTest(bytes.NewReader(append(bytes.Repeat([]byte{0xff}, 8), bytes.Repeat(draw, 2)...)))

				if mutation == "insert" {
					require.NoError(t, insert(identityTopic))
					evidenceRID(t, db, op)
				} else if mutation == "peer spend" {
					require.NoError(t, store.MarkUTXOsAsSpent(ctx, []*transaction.Outpoint{op}, otherTopic, &chainhash.Hash{5}))
					state, err := store.OutputState(otherTopic, op)
					require.NoError(t, err)
					require.Equal(t, storage.OutputSpent, state)
				} else {
					mark := func() error {
						return store.MarkUTXOsAsSpent(ctx, []*transaction.Outpoint{op}, identityTopic, &chainhash.Hash{5})
					}
					id := evidenceRID(t, db, op)
					before := readEvidenceRows(t, db)
					faults.rejectSpend = true
					require.ErrorIs(t, mark(), errEvidenceIO)
					require.Equal(t, before, readEvidenceRows(t, db))
					require.Zero(t, store.TopicSequenceRepairs())
					faults.rejectSpend = false
					require.NoError(t, mark())
					state, err := store.OutputState(identityTopic, op)
					require.NoError(t, err)
					require.Equal(t, storage.OutputSpent, state)
					_, err = db.Get([]byte(identityPrefix+"rgone:"+id), nil)
					require.NoError(t, err)
				}
				seq, err := store.TopicSequence(identityTopic)
				require.NoError(t, err)
				require.Equal(t, replacement, seq)
				require.EqualValues(t, 1, store.TopicSequenceRepairs())
				updatedPeerSeq, err := store.TopicSequence(otherTopic)
				require.NoError(t, err)
				require.Equal(t, otherSeq+1, updatedPeerSeq)

				batch := new(leveldb.Batch)
				annotation := []byte(identityPrefix + "test_stale")
				batch.Put(annotation, nil)
				committed, err := store.CommitIfRevision(identityTopic, captured, batch)
				require.NoError(t, err)
				require.False(t, committed)
				_, err = db.Get(annotation, nil)
				require.ErrorIs(t, err, leveldb.ErrNotFound)
			})
		}
	}
}

func TestIdentityEvidencePendingSpend(t *testing.T) {
	for _, name := range []string{"missing", "corrupt", "read-rid", "read-rvo", "read-gone"} {
		t.Run(name, func(t *testing.T) {
			db, err := leveldb.OpenFile(filepath.Join(t.TempDir(), "db"), nil)
			require.NoError(t, err)
			defer db.Close()
			faults := &evidenceDB{DB: db}
			store := storage.NewForBoot(faults)
			ctx := t.Context()
			beef, op := evidenceBEEF(t, evidenceCertificate(t, 3))
			require.NoError(t, store.InsertOutputs(ctx, identityTopic, &op.Txid, []uint32{0}, nil, beef, nil))
			id := evidenceRID(t, db, op)
			rid := []byte(identityPrefix + "rid:" + op.Txid.String() + ":0")
			switch name {
			case "missing":
				require.NoError(t, db.Delete(rid, nil))
			case "corrupt":
				require.NoError(t, db.Put(rid, []byte("corrupt"), nil))
			case "read-rid":
				faults.failedRead = rid
			case "read-rvo":
				faults.failedRead = []byte(identityPrefix + "rvo:" + id + ":" + op.Txid.String() + ":0")
			case "read-gone":
				faults.failedRead = []byte(identityPrefix + "rgone:" + id)
			}
			before := readEvidenceRows(t, db)
			err = store.MarkUTXOsAsSpent(ctx, []*transaction.Outpoint{op}, identityTopic, &chainhash.Hash{4})
			if faults.failedRead != nil {
				require.ErrorIs(t, err, errEvidenceIO)
				require.Equal(t, before, readEvidenceRows(t, db))
				return
			}
			require.NoError(t, err)
			_, err = db.Get([]byte(identityPrefix+"rpend:"+op.Txid.String()+":0"), nil)
			require.NoError(t, err)
			state, err := store.OutputState(identityTopic, op)
			require.NoError(t, err)
			require.Equal(t, storage.OutputSpent, state)
		})
	}
}

func TestIdentityEvidenceConcurrentStorage(t *testing.T) {
	db, err := leveldb.OpenFile(filepath.Join(t.TempDir(), "db"), nil)
	require.NoError(t, err)
	store := storage.New(db)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	const count = 8
	ready := make([]chan struct{}, count)
	points := make([]*transaction.Outpoint, count)
	beefs := make([]*transaction.Beef, count)
	for i := range count {
		ready[i] = make(chan struct{})
		beefs[i], points[i] = evidenceBEEF(t, evidenceCertificate(t, byte(i+1)))
	}
	var wg sync.WaitGroup
	errs := make(chan error, 3*count)
	start := make(chan struct{})
	for i := range count {
		wg.Go(func() {
			<-start
			errs <- store.InsertOutputs(ctx, identityTopic, &points[i].Txid, []uint32{0}, nil, beefs[i], nil)
			close(ready[i])
		})
		wg.Go(func() {
			<-ready[i]
			errs <- store.MarkUTXOsAsSpent(ctx, []*transaction.Outpoint{points[i]}, identityTopic, &chainhash.Hash{9})
		})
		wg.Go(func() {
			<-start
			rev, err := store.CaptureTopicRevision(identityTopic)
			if err == nil {
				batch := new(leveldb.Batch)
				batch.Put([]byte(identityPrefix+"race:"+points[i].Txid.String()), nil)
				_, err = store.CommitIfRevision(identityTopic, rev, batch)
			}
			store.OwedCount(identityTopic)
			errs <- err
		})
	}
	close(start)
	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()
	select {
	case <-done:
		defer db.Close()
	case <-ctx.Done():
		t.Fatal("storage mutations and owed read did not finish")
	}
	close(errs)
	for err := range errs {
		require.NoError(t, err)
	}
	for _, point := range points {
		state, err := store.OutputState(identityTopic, point)
		require.NoError(t, err)
		require.Equal(t, storage.OutputSpent, state)
		id := evidenceRID(t, db, point)
		_, err = db.Get([]byte(identityPrefix+"rgone:"+id), nil)
		require.NoError(t, err)
	}
}
