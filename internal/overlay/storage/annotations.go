package storage

import (
	"errors"
	"fmt"
	"strings"
	"sync"

	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/syndtr/goleveldb/leveldb"
)

// KV is a row an annotator adds to an engine mutation.
type KV struct{ Key, Value []byte }

// Reader exposes point reads while a spend batch is being prepared.
type Reader interface {
	Get(key []byte) ([]byte, error)
	Has(key []byte) (bool, error)
}

type annotationReader struct{ db database }

func (r annotationReader) Get(key []byte) ([]byte, error) { return r.db.Get(key, nil) }
func (r annotationReader) Has(key []byte) (bool, error)   { return r.db.Has(key, nil) }

// BatchAnnotator runs before insertMu. It must perform no I/O.
type BatchAnnotator func(txid chainhash.Hash, vout uint32, lockingScript []byte) ([]KV, error)

// SpendAnnotator runs under insertMu. It must take no locks of its own.
type SpendAnnotator func(r Reader, op *transaction.Outpoint) ([]KV, error)

type annotator[F any] struct {
	prefix string
	fn     F
}

type annotatorRegistry[F any] struct {
	mu      sync.RWMutex
	byTopic map[string]annotator[F]
}

func (r *annotatorRegistry[F]) register(topic, prefix string, fn F) {
	for _, reserved := range append(KeyPrefixes(), legacyOutputPrefix, DeclaredNamespacePrefix, "declared-coverage-invalid:", "oab:") {
		if strings.HasPrefix(reserved, prefix) || strings.HasPrefix(prefix, reserved) {
			panic("storage: annotator prefix overlaps storage namespace")
		}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, exists := r.byTopic[topic]; exists {
		panic("storage: duplicate annotator registration")
	}
	if r.byTopic == nil {
		r.byTopic = make(map[string]annotator[F])
	}
	r.byTopic[topic] = annotator[F]{prefix: prefix, fn: fn}
}

func (r *annotatorRegistry[F]) lookup(topic string) annotator[F] {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.byTopic[topic]
}

var batchAnnotators annotatorRegistry[BatchAnnotator]
var spendAnnotators annotatorRegistry[SpendAnnotator]
var derivedPrefixes annotatorRegistry[struct{}]

// RegisterDerivedPrefix authorizes revision-fenced writes without an engine hook.
func RegisterDerivedPrefix(topic, keyPrefix string) {
	derivedPrefixes.register(topic, keyPrefix, struct{}{})
}

// RegisterBatchAnnotator associates an admission hook with a topic and its row prefix.
func RegisterBatchAnnotator(topic, keyPrefix string, fn BatchAnnotator) {
	if fn == nil {
		panic("storage: nil batch annotator")
	}
	batchAnnotators.register(topic, keyPrefix, fn)
}

// RegisterSpendAnnotator associates a spend hook with a topic and its row prefix.
func RegisterSpendAnnotator(topic, keyPrefix string, fn SpendAnnotator) {
	if fn == nil {
		panic("storage: nil spend annotator")
	}
	spendAnnotators.register(topic, keyPrefix, fn)
}

func (s *Storage) annotateOutputs(topic string, txid *chainhash.Hash, outputs []uint32, beef *transaction.Beef) (map[uint32][]KV, error) {
	a := batchAnnotators.lookup(topic)
	if a.fn == nil {
		return nil, nil
	}
	if beef == nil {
		return nil, errors.New("storage: annotation requires BEEF")
	}
	if len(outputs) == 0 {
		return nil, nil
	}
	tx := beef.FindTransactionByHash(txid)
	if tx == nil {
		return nil, errors.New("storage: annotation transaction unavailable")
	}
	rows := make(map[uint32][]KV, len(outputs))
	for _, vout := range outputs {
		if _, seen := rows[vout]; seen {
			continue
		}
		if uint64(vout) >= uint64(len(tx.Outputs)) || tx.Outputs[vout] == nil || tx.Outputs[vout].LockingScript == nil {
			return nil, errors.New("storage: annotation locking script unavailable")
		}
		if s.batchAnnotatorHook != nil {
			if err := s.batchAnnotatorHook(); err != nil {
				return nil, fmt.Errorf("storage: annotate insert: %w", err)
			}
		}
		kvs, err := a.fn(*txid, vout, *tx.Outputs[vout].LockingScript)
		if err != nil {
			return nil, fmt.Errorf("storage: annotate insert: %w", err)
		}
		if err := checkAnnotationKeys(a.prefix, kvs); err != nil {
			return nil, err
		}
		rows[vout] = kvs
	}
	return rows, nil
}

func (s *Storage) annotateSpend(batch *leveldb.Batch, topic string, op *transaction.Outpoint) error {
	a := spendAnnotators.lookup(topic)
	if a.fn == nil {
		return nil
	}
	rows, err := a.fn(annotationReader{s.db}, op)
	if err != nil {
		return fmt.Errorf("storage: annotate spend: %w", err)
	}
	if err := checkAnnotationKeys(a.prefix, rows); err != nil {
		return err
	}
	putAnnotations(batch, rows)
	return nil
}

var errAnnotationKey = errors.New("storage: key outside annotation prefix")

func checkAnnotationKeys(prefix string, rows []KV) error {
	for _, kv := range rows {
		if !strings.HasPrefix(string(kv.Key), prefix) {
			return errAnnotationKey
		}
	}
	return nil
}

func putAnnotations(batch *leveldb.Batch, rows []KV) {
	for _, kv := range rows {
		batch.Put(kv.Key, kv.Value)
	}
}
