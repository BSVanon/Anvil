package wallet

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"sync"
	"time"

	sdk "github.com/bsv-blockchain/go-sdk/wallet"
	"github.com/syndtr/goleveldb/leveldb"
	"github.com/syndtr/goleveldb/leveldb/util"
)

const (
	PaymentChallengeTTL = 10 * time.Minute
	PaymentScanGrace    = 24 * time.Hour
	maxPaymentScripts   = 10_000
)

var ErrPaymentScriptStoreFull = errors.New("payment script store is full")

var paymentScriptPrefix = []byte("payment-script/")

// PaymentScript is one non-secret child script issued by the payment gate.
type PaymentScript struct {
	Binding      string       `json:"binding"`
	ScriptHex    string       `json:"script"`
	Protocol     sdk.Protocol `json:"protocol"`
	KeyID        string       `json:"keyID"`
	Counterparty string       `json:"counterparty"`
	ExpiresAt    int64        `json:"expiresAt"`
	PendingTxID  string       `json:"pendingTxID,omitempty"`
	PendingVout  uint32       `json:"pendingVout,omitempty"`
}

// PaymentScriptStore shares the wallet's durable LevelDB without putting
// challenge data anywhere outside wallet-owned storage.
type PaymentScriptStore struct {
	db *leveldb.DB
	mu sync.Mutex
}

func newPaymentScriptStore(db *leveldb.DB) *PaymentScriptStore {
	return &PaymentScriptStore{db: db}
}

// Save records an issued script durably before it is returned to a payer.
func (s *PaymentScriptStore) Save(record PaymentScript, now time.Time) error {
	if s == nil || s.db == nil || record.Binding == "" || record.ScriptHex == "" || record.KeyID == "" {
		return errors.New("invalid payment script record")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	count, err := s.pruneAndCount(now)
	if err != nil {
		return err
	}
	if count >= maxPaymentScripts {
		return ErrPaymentScriptStoreFull
	}
	raw, err := json.Marshal(record)
	if err != nil {
		return err
	}
	return s.db.Put(paymentScriptKey(record), raw, invoiceSyncWrite)
}

// MarkPending keeps an accepted outpoint discoverable until the scanner has
// inserted it, even after the ordinary challenge grace has elapsed.
func (s *PaymentScriptStore) MarkPending(record PaymentScript, txid string, vout uint32) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	record.PendingTxID = txid
	record.PendingVout = vout
	raw, err := json.Marshal(record)
	if err != nil {
		return err
	}
	return s.db.Put(paymentScriptKey(record), raw, invoiceSyncWrite)
}

// Complete removes a script record after its accepted output is in the wallet.
func (s *PaymentScriptStore) Complete(record PaymentScript) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.db.Delete(paymentScriptKey(record), invoiceSyncWrite)
}

// ActiveForBinding returns unexpired scripts issued for one request shape.
func (s *PaymentScriptStore) ActiveForBinding(binding string, now time.Time) ([]PaymentScript, error) {
	return s.list(func(record PaymentScript) bool {
		return record.Binding == binding && record.ExpiresAt >= now.Unix()
	})
}

// ScanCandidates returns scripts through the bounded post-expiry scan grace.
func (s *PaymentScriptStore) ScanCandidates(now time.Time) ([]PaymentScript, error) {
	oldest := now.Add(-PaymentScanGrace).Unix()
	return s.list(func(record PaymentScript) bool {
		return record.PendingTxID != "" || record.ExpiresAt >= oldest
	})
}

func (s *PaymentScriptStore) list(keep func(PaymentScript) bool) ([]PaymentScript, error) {
	if s == nil || s.db == nil {
		return nil, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	var records []PaymentScript
	iter := s.db.NewIterator(util.BytesPrefix(paymentScriptPrefix), nil)
	defer iter.Release()
	for iter.Next() {
		var record PaymentScript
		if json.Unmarshal(iter.Value(), &record) == nil && keep(record) {
			records = append(records, record)
		}
	}
	return records, iter.Error()
}

func (s *PaymentScriptStore) pruneAndCount(now time.Time) (int, error) {
	oldest := now.Add(-PaymentScanGrace).Unix()
	batch := new(leveldb.Batch)
	count := 0
	iter := s.db.NewIterator(util.BytesPrefix(paymentScriptPrefix), nil)
	for iter.Next() {
		var record PaymentScript
		if json.Unmarshal(iter.Value(), &record) != nil || (record.PendingTxID == "" && record.ExpiresAt < oldest) {
			batch.Delete(append([]byte{}, iter.Key()...))
			continue
		}
		count++
	}
	err := iter.Error()
	iter.Release()
	if err != nil {
		return 0, err
	}
	if batch.Len() > 0 {
		err = s.db.Write(batch, invoiceSyncWrite)
	}
	return count, err
}

func paymentScriptKey(record PaymentScript) []byte {
	digest := sha256.Sum256([]byte(record.Binding + "\x00" + record.ScriptHex + "\x00" + record.KeyID))
	return append(append([]byte{}, paymentScriptPrefix...), []byte(hex.EncodeToString(digest[:]))...)
}
