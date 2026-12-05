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
	"sort"
	"strings"
	"sync"

	"github.com/BSVanon/Anvil/internal/fsutil"
	anvilwallet "github.com/BSVanon/Anvil/internal/wallet"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/wdk"
)

// A BRC-105 payment whose prefix is claimed has no other copy on the node
// until the wallet inserts it. brc105RecoveryStore keeps, from before the
// claim until the insertion's outcome is known, what insertion needs: the
// verified Atomic BEEF, the output index and the signing tuple (protocol,
// prefix and suffix, payer) sealed to the node wallet by
// anvilwallet.SealEarningsDerivation, so no payer key or prefix is on disk in
// the clear. A node that stops in between finds the record at startup and
// inserts the output then.
const (
	brc105RecoveryDir = "payment-brc105-pending"
	// brc105RecoveryCapacity bounds the records kept at once. A record lives
	// only while its payment is being inserted, or after a stop until the
	// next start inserts it; past the bound new payments get a 503.
	brc105RecoveryCapacity = 256
	brc105RecoveryMaxBytes = 2 * maxPaymentHeaderBytes
)

var errBRC105RecoveryFull = errors.New("BRC-105 recovery store is full")

type brc105RecoveryRecord struct {
	TxID        string `json:"txid"`
	BEEF        []byte `json:"beef"`
	OutputIndex uint32 `json:"outputIndex"`
	Derivation  string `json:"derivation"`
}

type brc105RecoveryStore struct {
	mu     sync.Mutex
	dir    string
	count  int
	closed bool
}

func openBRC105RecoveryStore(dataDir string) (*brc105RecoveryStore, error) {
	dir := filepath.Join(dataDir, brc105RecoveryDir)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("create BRC-105 recovery directory: %w", err)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, fmt.Errorf("read BRC-105 recovery directory: %w", err)
	}
	s := &brc105RecoveryStore{dir: dir}
	for _, entry := range entries {
		switch name := entry.Name(); {
		case strings.HasSuffix(name, ".tmp"):
			// A save that never completed: its prefix claim was never tried.
			_ = os.Remove(filepath.Join(dir, name))
		case strings.HasSuffix(name, ".json"):
			s.count++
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
	data, err := json.Marshal(rec)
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
	if err := s.writeDurably(name, data); err != nil {
		s.unreserve()
		return "", err
	}
	return name, nil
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
		_ = os.Remove(final)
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
	if s.closed || name == "" {
		return
	}
	if err := os.Remove(filepath.Join(s.dir, name)); err == nil {
		s.count--
		_ = fsutil.SyncDir(s.dir)
	}
}

// recordsOf lists the pending records of txid (save names them txid-nonce).
func (s *brc105RecoveryStore) recordsOf(txid string) []string {
	names, err := s.pending()
	if err != nil {
		return nil
	}
	var of []string
	for _, name := range names {
		if strings.HasPrefix(name, txid+"-") {
			of = append(of, name)
		}
	}
	return of
}

// hasTxID reports whether a record of txid is pending: an earlier attempt's
// insertion did not complete, and this node answered retry-the-same-transaction.
func (s *brc105RecoveryStore) hasTxID(txid string) bool { return len(s.recordsOf(txid)) > 0 }

// removeTxID deletes every record of txid once the payment's outcome is
// known for good (inserted, or refused by the wallet): this attempt's and any
// an earlier attempt kept when its insertion did not complete.
func (s *brc105RecoveryStore) removeTxID(txid string) {
	for _, name := range s.recordsOf(txid) {
		s.remove(name)
	}
}

func (s *brc105RecoveryStore) close() {
	s.mu.Lock()
	s.closed = true
	s.mu.Unlock()
}

func (s *brc105RecoveryStore) pending() ([]string, error) {
	entries, err := os.ReadDir(s.dir)
	if err != nil {
		return nil, err
	}
	var names []string
	for _, entry := range entries {
		if strings.HasSuffix(entry.Name(), ".json") {
			names = append(names, entry.Name())
		}
	}
	sort.Strings(names)
	return names, nil
}

func (s *brc105RecoveryStore) read(name string) (brc105RecoveryRecord, error) {
	var rec brc105RecoveryRecord
	f, err := os.Open(filepath.Join(s.dir, name))
	if err != nil {
		return rec, err
	}
	defer f.Close()
	dec := json.NewDecoder(io.LimitReader(f, brc105RecoveryMaxBytes))
	if err := dec.Decode(&rec); err != nil || rec.TxID == "" || len(rec.BEEF) == 0 || rec.Derivation == "" {
		return rec, errors.New("BRC-105 recovery record is unreadable")
	}
	return rec, nil
}

// keepBRC105Payment seals the signing tuple and records the payment durably
// before its prefix is claimed, and only for a prefix the claim would accept
// (a retry already holds its claim) and while the recovery store has room:
// a full store refuses before the seal, so no wallet call is spent on a
// payment the node cannot keep. It answers the request itself when it
// refuses.
func (pg *PaymentGate) keepBRC105Payment(w http.ResponseWriter, r *http.Request, prefix, identityTag string, retry bool,
	rec brc105RecoveryRecord, derivation anvilwallet.EarningsDerivation) (string, string, bool) {
	if err := pg.brc105.prefixes.check(prefix, identityTag); err != nil && !retry {
		writeBRC105ClaimRefusal(w, err)
		return "", "", false
	}
	if err := pg.brc105.recovery.reserve(); err != nil {
		writeCodedUnavailable(w, directPaymentBusyRetry, "ERR_PAYMENT_RECORDING", "The payment could not be recorded.")
		return "", "", false
	}
	sealed, err := anvilwallet.SealEarningsDerivation(r.Context(), pg.brc105.wallet, derivation, "paymentMiddleware")
	if err != nil {
		pg.brc105.recovery.unreserve()
		writeCodedError(w, http.StatusServiceUnavailable, "ERR_PAYMENT_RECORDING", "The payment could not be recorded.")
		return "", "", false
	}
	rec.Derivation = sealed
	name, err := pg.brc105.recovery.save(rec)
	if err != nil {
		writeCodedError(w, http.StatusServiceUnavailable, "ERR_PAYMENT_RECORDING", "The payment could not be recorded.")
		return "", "", false
	}
	return name, sealed, true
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

// resumeBRC105Payments inserts every payment a stop left between its prefix
// claim and its insertion, under one deadline. A record is deleted only once
// the wallet holds its transaction; any other outcome keeps it for the next
// start.
func (pg *PaymentGate) resumeBRC105Payments() {
	names, err := pg.brc105.recovery.pending()
	if err != nil {
		pg.logger.Error("BRC-105 payments kept from before a stop could not be listed")
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), brc121RecordTimeout)
	defer cancel()
	kept := 0
	for _, name := range names {
		if err := pg.resumeBRC105Payment(ctx, name); err != nil {
			kept++
		}
	}
	if kept > 0 {
		pg.logger.Error("BRC-105 payments kept from before a stop were not inserted; they stay for the next start", "count", kept)
	}
}

func (pg *PaymentGate) resumeBRC105Payment(ctx context.Context, name string) error {
	rec, err := pg.brc105.recovery.read(name)
	if err != nil {
		return err
	}
	if pg.brc105WalletHolds(ctx, rec.TxID) {
		pg.brc105.recovery.remove(name)
		return nil
	}
	if err := anvilwallet.InternalizeSealedEarnings(ctx, pg.brc105.wallet, rec.BEEF, rec.OutputIndex, rec.Derivation,
		"Payment for request", nil, "paymentMiddleware"); err != nil {
		return err
	}
	pg.brc105.recovery.remove(name)
	return nil
}
