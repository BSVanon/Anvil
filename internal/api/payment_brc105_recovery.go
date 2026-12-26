package api

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/BSVanon/Anvil/internal/fsutil"
	anvilwallet "github.com/BSVanon/Anvil/internal/wallet"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/wdk"
)

// A BRC-105 payment whose prefix is claimed has no other copy on the node
// until the wallet inserts it. brc105RecoveryStore keeps, from before the
// claim until the request is served or the inserted record expires, what insertion needs: the
// verified Atomic BEEF, the output index and the signing tuple (protocol,
// prefix and suffix, payer) sealed to the node wallet by
// anvilwallet.SealEarningsDerivation, so no payer key or prefix is on disk in
// the clear. A node that stops in between finds the record at startup and
// inserts the output then.
const (
	brc105RecoveryDir = "payment-brc105-pending"
	// brc105RecoveryCapacity bounds both pending and inserted records.
	brc105RecoveryCapacity = 256
	brc105RecoveryMaxBytes = 2 * maxPaymentHeaderBytes
	// Include the normalized Atomic BEEF in base64, the sealed derivation,
	// and fixed record metadata. The recovery capacity also bounds disk use.
	brc105StorageRecoveryMaxBytes = 3 * maxBRC105MultipartPaymentBytes
	brc105RecoveryTTL             = 15 * time.Minute
)

var errBRC105RecoveryFull = errors.New("BRC-105 recovery store is full")

type brc105RecoveryRecord struct {
	TxID        string `json:"txid"`
	BEEF        []byte `json:"beef"`
	OutputIndex uint32 `json:"outputIndex"`
	Derivation  string `json:"derivation"`
	Request     string `json:"request,omitempty"`
	Generation  string `json:"generation,omitempty"`
	Scope       string `json:"scope,omitempty"`
	Price       int    `json:"price,omitempty"`
	Expires     int64  `json:"expires,omitempty"`
	Inserted    bool   `json:"inserted,omitempty"`
}

func (rec brc105RecoveryRecord) expired(now time.Time) bool {
	return rec.Inserted && now.Unix() >= rec.Expires
}

type brc105RecoveryStore struct {
	mu     sync.Mutex
	dir    string
	count  int
	closed bool
	// live names the records of requests still running: a retry pass
	// (payment_brc105_retry.go) leaves those to their request.
	live map[string]struct{}
	// kept counts records by txid for prefix-journal retention.
	kept map[string]int
	// unresolved is how many records the last retry pass left in place.
	unresolved int
	// refused counts the records a retry pass deleted on a conclusive wallet
	// refusal since the store opened (payment_brc105_retry.go).
	refused int
	// passMu serializes retry passes: the startup pass and the scan ticks.
	passMu sync.Mutex
	// diskFree reads the free space under dir for canRecord and hasLargeRoom
	// (storage.DiskFree when nil).
	diskFree func(string) (int64, error)
	now      func() time.Time
}

func openBRC105RecoveryStore(dataDir string) (*brc105RecoveryStore, error) {
	if strings.TrimSpace(dataDir) == "" {
		return nil, errors.New("BRC-105 requires a data directory")
	}
	dir := filepath.Join(dataDir, brc105RecoveryDir)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("create BRC-105 recovery directory: %w", err)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, fmt.Errorf("read BRC-105 recovery directory: %w", err)
	}
	s := &brc105RecoveryStore{dir: dir, live: map[string]struct{}{}, kept: map[string]int{}, now: time.Now}
	for _, entry := range entries {
		switch name := entry.Name(); {
		case strings.HasSuffix(name, ".tmp"):
			// A save that never completed: its prefix claim was never tried.
			_ = os.Remove(filepath.Join(dir, name))
		case strings.HasSuffix(name, ".consumed"):
			_ = os.Remove(filepath.Join(dir, name))
		case strings.HasSuffix(name, ".json"):
			s.count++
			s.kept[recoveryTxID(name)]++
		}
	}
	return s, nil
}

// reserve takes one slot of the store for a record about to be saved, so a
// request learns the store is full before it seals anything. A reservation
// is consumed by save or given back by unreserve.
func (s *brc105RecoveryStore) reserve() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || s.count >= brc105RecoveryCapacity {
		return errBRC105RecoveryFull
	}
	s.count++
	return nil
}

// unreserve gives back a reserved slot whose record was not saved.
func (s *brc105RecoveryStore) unreserve() {
	s.mu.Lock()
	s.count--
	s.mu.Unlock()
}

// save writes rec durably, in the slot reserve took, under a name of its own,
// so a concurrent request for the same transaction never removes this
// request's record. The slot is given back when the write fails.
func (s *brc105RecoveryStore) save(rec brc105RecoveryRecord) (string, error) {
	data, err := rec.encode()
	if err != nil {
		s.unreserve()
		return "", err
	}
	var nonce [8]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		s.unreserve()
		return "", err
	}
	name := rec.TxID + "-" + hex.EncodeToString(nonce[:]) + ".json"
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.writeDurably(name, data); err != nil {
		_ = os.Remove(filepath.Join(s.dir, name))
		s.count--
		return "", err
	}
	s.live[name] = struct{}{}
	s.kept[rec.TxID]++
	return name, nil
}

// release lets go of a record its request keeps for a retry or the next
// start: from now on a retry pass may insert it.
func (s *brc105RecoveryStore) release(name string) {
	s.mu.Lock()
	delete(s.live, name)
	s.mu.Unlock()
}

func (s *brc105RecoveryStore) writeDurably(name string, data []byte) error {
	final := filepath.Join(s.dir, name)
	tmp := final + ".tmp"
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	_, err = f.Write(data)
	if err == nil {
		err = f.Sync()
	}
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err == nil {
		err = os.Rename(tmp, final)
	}
	if err != nil {
		_ = os.Remove(tmp)
		return err
	}
	if err := fsutil.SyncDir(s.dir); err != nil {
		return err
	}
	return nil
}

// remove deletes a record once its payment's outcome is known. It does
// nothing after close, the stop, so a request still running then cannot
// remove a record the next start needs.
func (s *brc105RecoveryStore) remove(name string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	_ = s.removeLocked(name)
}

func (s *brc105RecoveryStore) removeLocked(name string) error {
	if s.closed {
		return errors.New("BRC-105 recovery store is closed")
	}
	if err := os.Remove(filepath.Join(s.dir, name)); err != nil {
		return err
	}
	s.removed(name)
	return fsutil.SyncDir(s.dir)
}

// consume durably takes a payable record out of circulation. If syncing the
// rename fails, restore the original before releasing its live reservation.
func (s *brc105RecoveryStore) consume(name string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return errors.New("BRC-105 recovery store is closed")
	}
	path := filepath.Join(s.dir, name)
	done := path + ".consumed"
	if err := os.Rename(path, done); err != nil {
		return err
	}
	syncErr := fsutil.SyncDir(s.dir)
	if syncErr != nil {
		if err := os.Rename(done, path); err == nil {
			return syncErr
		}
	}
	s.removed(name)
	_ = os.Remove(done)
	return syncErr
}

// retryable lists the pending records no running request owns.
func (s *brc105RecoveryStore) retryable() []string {
	names, err := s.pending()
	if err != nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	free := names[:0]
	for _, name := range names {
		if _, owned := s.live[name]; !owned {
			free = append(free, name)
		}
	}
	return free
}

// lookup finds a record without claiming it. A handler or retry pass must
// acquire the record again before it settles or consumes the payment.
func (s *brc105RecoveryStore) lookup(txid string) (string, brc105RecoveryRecord, bool) {
	for _, name := range s.recordsOf(txid) {
		rec, err := s.read(name)
		if err != nil {
			continue
		}
		return name, rec, true
	}
	return "", brc105RecoveryRecord{}, false
}

func (s *brc105RecoveryStore) take(name string) (brc105RecoveryRecord, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, owned := s.live[name]; owned || s.closed {
		return brc105RecoveryRecord{}, false, nil
	}
	rec, err := s.read(name)
	if err != nil {
		return brc105RecoveryRecord{}, false, err
	}
	s.live[name] = struct{}{}
	return rec, true, nil
}

func (s *brc105RecoveryStore) markInserted(name string, rec brc105RecoveryRecord) error {
	if !rec.Inserted {
		rec.Inserted = true
		rec.Expires = s.now().Add(brc105RecoveryTTL).Unix()
	}
	data, err := rec.encode()
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, owned := s.live[name]; s.closed || !owned {
		return errors.New("BRC-105 recovery record is unavailable")
	}
	return s.writeDurably(name, data)
}

func (s *brc105RecoveryStore) ready() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return !s.closed && s.count < brc105RecoveryCapacity
}

func (s *brc105RecoveryStore) close() {
	s.mu.Lock()
	s.closed = true
	s.mu.Unlock()
}

func (rec brc105RecoveryRecord) hasStorageBinding() bool {
	return strings.HasPrefix(rec.Request, brc105StorageRecoveryVersion)
}

func (rec brc105RecoveryRecord) encode() ([]byte, error) {
	data, err := json.Marshal(rec)
	if rec.hasLargeRecordBinding() && len(data) > brc105StorageRecoveryMaxBytes {
		return nil, errors.New("BRC-105 recovery record exceeds the storage limit")
	}
	return data, err
}

func (s *brc105RecoveryStore) read(name string) (brc105RecoveryRecord, error) {
	var rec brc105RecoveryRecord
	f, err := os.Open(filepath.Join(s.dir, name))
	if err != nil {
		return rec, err
	}
	defer f.Close()
	dec := json.NewDecoder(io.LimitReader(f, brc105StorageRecoveryMaxBytes))
	if err := dec.Decode(&rec); err != nil || rec.TxID == "" || len(rec.BEEF) == 0 || rec.Derivation == "" ||
		(!rec.hasLargeRecordBinding() && dec.InputOffset() > brc105RecoveryMaxBytes) {
		return rec, errors.New("BRC-105 recovery record is unreadable")
	}
	if rec.Inserted && rec.Expires == 0 {
		info, err := f.Stat()
		if err != nil {
			return rec, err
		}
		rec.Expires = info.ModTime().Add(brc105RecoveryTTL).Unix()
	}
	return rec, nil
}

// keepBRC105Payment seals the signing tuple and records the payment durably
// before its prefix is claimed, and only for a prefix the claim would accept
// and while the recovery store has room:
// a full store refuses before the seal, so no wallet call is spent on a
// payment the node cannot keep. It answers the request itself when it refuses.
func (pg *PaymentGate) keepBRC105Payment(w http.ResponseWriter, r *http.Request, prefix, identityTag string,
	rec brc105RecoveryRecord, derivation anvilwallet.EarningsDerivation) (string, brc105RecoveryRecord, bool) {
	if err := pg.brc105.prefixes.check(prefix, identityTag); err != nil {
		if errors.Is(err, errBRC105PrefixUsed) && replayUsedBRC105Result(w, r) {
			return "", rec, false
		}
		writeBRC105ClaimRefusal(w, err)
		return "", rec, false
	}
	if err := pg.brc105.recovery.reserve(); err != nil {
		writeCodedUnavailable(w, directPaymentBusyRetry, "ERR_PAYMENT_RECORDING", "The payment could not be recorded.")
		return "", rec, false
	}
	sealed, err := anvilwallet.SealEarningsDerivation(r.Context(), pg.brc105.wallet, derivation, "paymentMiddleware")
	if err != nil {
		pg.brc105.recovery.unreserve()
		writeCodedError(w, http.StatusServiceUnavailable, "ERR_PAYMENT_RECORDING", "The payment could not be recorded.")
		return "", rec, false
	}
	rec.Derivation = sealed
	name, err := pg.brc105.recovery.save(rec)
	if err != nil {
		// Retry-After where 4851987d sent it (storage, /broadcast, POST /data)
		// and on a multipart payment; a header payment elsewhere answers as before.
		if row, ok := brc105MultipartRow(r); ok && (row.offerNeedsLargeRecord || row.recovery == recoveryStorageV1 || hasBRC105MultipartPayment(r)) {
			setRetryAfter(w, directPaymentBusyRetry)
		}
		writeCodedError(w, http.StatusServiceUnavailable, "ERR_PAYMENT_RECORDING", "The payment could not be recorded.")
		return "", rec, false
	}
	return name, rec, true
}

func writeBRC105ClaimRefusal(w http.ResponseWriter, err error) {
	if errors.Is(err, errBRC105PrefixUnavailable) {
		writeCodedError(w, http.StatusServiceUnavailable, "ERR_PAYMENT_RECORDING", "The payment claim could not be recorded.")
		return
	}
	writeCodedError(w, http.StatusBadRequest, "ERR_INVALID_DERIVATION_PREFIX", "The BRC-105 derivation prefix is unknown, expired or already used.")
}

// brc105TxHolder is the toolbox wallet's read of whether it already holds a
// transaction, the same read BRC-121's walletHolds makes.
type brc105TxHolder interface {
	ListTransactions(ctx context.Context, args wdk.ListTransactionsArgs, originator string) (*wdk.ListTransactionsResult, error)
}
