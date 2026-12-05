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

// ErrPaymentScriptUsed refuses a claim on a script that already admitted a
// payment by another transaction: each issued script admits one payment at
// the gate.
var ErrPaymentScriptUsed = errors.New("payment script already admitted another payment")

// LegacyPaymentProtocol names the signing data of a checked fixed-address
// payment: its record is for one outpoint only, so completing it deletes it.
const LegacyPaymentProtocol = "identity payment"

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
	// ConsumedTxID is the one transaction the gate admitted, or is deciding
	// on, for this script. The record stays for the scanner after that.
	ConsumedTxID string `json:"consumedTxID,omitempty"`
}

// PaymentScriptStore shares the wallet's durable LevelDB without putting
// challenge data anywhere outside wallet-owned storage.
type PaymentScriptStore struct {
	db *leveldb.DB
	mu sync.Mutex
	// limit caps the records kept: live, within the scan grace, or pending.
	limit int
}

func newPaymentScriptStore(db *leveldb.DB) *PaymentScriptStore {
	return &PaymentScriptStore{db: db, limit: maxPaymentScripts}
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
	if count >= s.limit {
		return ErrPaymentScriptStoreFull
	}
	raw, err := json.Marshal(record)
	if err != nil {
		return err
	}
	return s.db.Put(paymentScriptKey(record), raw, invoiceSyncWrite)
}

// Claim durably marks a script consumed by txid before the payment is sent to
// the network. Claiming again for the same txid succeeds, so the same
// transaction can be retried; any other transaction gets ErrPaymentScriptUsed.
func (s *PaymentScriptStore) Claim(record PaymentScript, txid string) error {
	if s == nil || s.db == nil || txid == "" {
		return errors.New("invalid payment script claim")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	stored, err := s.read(record)
	if err != nil {
		return err
	}
	switch stored.ConsumedTxID {
	case txid:
		return nil
	case "":
		stored.ConsumedTxID = txid
		return s.write(stored)
	default:
		return ErrPaymentScriptUsed
	}
}

// MarkPending keeps an accepted outpoint discoverable until the scanner has
// inserted it, even after the ordinary challenge grace has elapsed. The
// script stays consumed by txid.
func (s *PaymentScriptStore) MarkPending(record PaymentScript, txid string, vout uint32) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	record.PendingTxID = txid
	record.PendingVout = vout
	record.ConsumedTxID = txid
	return s.write(record)
}

// CheckedLegacyPayment is the record of a checked fixed-address payment: one
// outpoint of the node's own script, pending from before the payment is sent
// to the network, so that after a stop at any later point the scanner puts
// the coin in earnings rather than bond or default.
func CheckedLegacyPayment(scriptHex, txid string, vout uint32, now time.Time) PaymentScript {
	return PaymentScript{
		Binding: "legacy/" + txid, ScriptHex: scriptHex,
		Protocol: sdk.Protocol{Protocol: LegacyPaymentProtocol}, KeyID: "identity/" + txid,
		Counterparty: "self", ExpiresAt: now.Unix(),
		PendingTxID: txid, PendingVout: vout, ConsumedTxID: txid,
	}
}

// Forget deletes a checked fixed-address payment's record once the network
// has conclusively refused its transaction. It touches only a legacy record
// pending at txid:vout.
func (s *PaymentScriptStore) Forget(record PaymentScript, txid string, vout uint32) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	stored, err := s.read(record)
	if errors.Is(err, leveldb.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if stored.Protocol.Protocol != LegacyPaymentProtocol || stored.PendingTxID != txid || stored.PendingVout != vout {
		return nil
	}
	return s.db.Delete(paymentScriptKey(stored), invoiceSyncWrite)
}

// Complete clears the pending marker once the outpoint txid:vout is in the
// wallet. The record and its signing data stay, consumed, so the scanner keeps
// finding later coins sent to the script until expiry plus grace, when it is
// pruned; a record for one legacy outpoint has no later use and is deleted.
// Completing any other outpoint of the script changes nothing.
func (s *PaymentScriptStore) Complete(record PaymentScript, txid string, vout uint32) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	stored, err := s.read(record)
	if errors.Is(err, leveldb.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if stored.PendingTxID == "" || stored.PendingTxID != txid || stored.PendingVout != vout {
		return nil
	}
	if stored.Protocol.Protocol == LegacyPaymentProtocol {
		return s.db.Delete(paymentScriptKey(stored), invoiceSyncWrite)
	}
	stored.PendingTxID, stored.PendingVout = "", 0
	return s.write(stored)
}

// read returns the stored copy of record. The caller holds s.mu.
func (s *PaymentScriptStore) read(record PaymentScript) (PaymentScript, error) {
	raw, err := s.db.Get(paymentScriptKey(record), nil)
	if err != nil {
		return PaymentScript{}, err
	}
	var stored PaymentScript
	if err := json.Unmarshal(raw, &stored); err != nil {
		return PaymentScript{}, err
	}
	return stored, nil
}

// write stores record with a synced write. The caller holds s.mu.
func (s *PaymentScriptStore) write(record PaymentScript) error {
	raw, err := json.Marshal(record)
	if err != nil {
		return err
	}
	return s.db.Put(paymentScriptKey(record), raw, invoiceSyncWrite)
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
