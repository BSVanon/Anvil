package api

import (
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"sync"
	"time"

	anvilstore "github.com/BSVanon/Anvil/internal/store"
	sdk "github.com/bsv-blockchain/go-sdk/wallet"
	"github.com/syndtr/goleveldb/leveldb"
	"github.com/syndtr/goleveldb/leveldb/opt"
	"github.com/syndtr/goleveldb/leveldb/util"

	"github.com/BSVanon/Anvil/internal/netguard"
)

// The journal keeps each BRC-121 payment the node verified but did not
// record. The payer's wallet broadcasts a payment before the node sees it
// (402-pay client.ts:74-94), so a payment that passed every check but was not
// recorded (ARC busy, slow or unreachable, its answer still on its way, or
// the wallet failing) may still be mined, paying a key the node wallet finds
// only from the payment's own remittance. The journal keeps that remittance,
// with the payment, until the sweep (brc121_sweep.go) records it or learns
// the network refused it. A payment ARC refused outright is never kept.

const (
	// maxBRC121JournalEntries bounds the journal. A payment that would go
	// past it is not kept, and is counted and logged.
	maxBRC121JournalEntries = 4096
	// brc121JournalTTL is how long an entry is kept before the sweep drops
	// it.
	brc121JournalTTL = 7 * 24 * time.Hour
)

var errBRC121JournalFull = errors.New("the unclaimed-payment journal is full")
var errBRC121BindingMismatch = errors.New("the kept payment belongs to a different request")

// brc121Entry is one kept payment: what recording it needs, and when it was
// kept.
type brc121Entry struct {
	TxID             string `json:"txid"`
	Vout             uint32 `json:"vout"`
	Nonce            string `json:"nonce"`
	Time             string `json:"time"`
	Sender           string `json:"sender,omitempty"` // legacy plaintext records only
	SenderCiphertext string `json:"sender_ciphertext,omitempty"`
	Satoshis         uint64 `json:"satoshis"`
	Price            int    `json:"price,omitempty"`
	BEEF             []byte `json:"beef"` // the subject's closure, as an Atomic BEEF
	Kept             int64  `json:"kept"` // unix seconds, the node's clock
	Binding          string `json:"binding,omitempty"`
	Generation       string `json:"generation,omitempty"`
	Recording        bool   `json:"recording,omitempty"`
}

// releasedFormat reports the journal shape written by released v3.7.0. Those
// entries predate request bindings and price snapshots, so retries use the
// current price and receive no binding check, as they did in that release.
func (e *brc121Entry) releasedFormat() bool {
	return e.Binding == "" && e.Price == 0
}

func (e *brc121Entry) recoversRequest(binding string) bool {
	return e.releasedFormat() || (e.Binding != "" && e.Binding == binding)
}

// brc121Journal is the journal's LevelDB, with every entry's txid and keep
// time held in memory so its size and age are read without loading a BEEF.
// Writes are synced.
type brc121Journal struct {
	db     *leveldb.DB
	mu     sync.Mutex
	kept   map[string]int64 // txid -> Kept
	closed bool
}

var (
	brc121EntryPrefix = []byte("e/")
	brc121KeptPrefix  = []byte("k/")
	brc121Sync        = &opt.WriteOptions{Sync: true}
)

func openBRC121Journal(dir string) (*brc121Journal, error) {
	db, err := anvilstore.OpenWithRecover(dir, nil)
	if err != nil {
		return nil, fmt.Errorf("open the BRC-121 journal: %w", err)
	}
	j := &brc121Journal{db: db, kept: make(map[string]int64)}
	it := db.NewIterator(util.BytesPrefix(brc121KeptPrefix), nil)
	for it.Next() {
		if v := it.Value(); len(v) == 8 {
			j.kept[string(it.Key()[len(brc121KeptPrefix):])] = int64(binary.BigEndian.Uint64(v))
		}
	}
	it.Release()
	if err := it.Error(); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("read the BRC-121 journal: %w", err)
	}
	return j, nil
}

func (j *brc121Journal) close() error {
	j.mu.Lock()
	defer j.mu.Unlock()
	j.closed = true
	return j.db.Close()
}

func (j *brc121Journal) ready() bool {
	j.mu.Lock()
	defer j.mu.Unlock()
	return !j.closed && len(j.kept) < maxBRC121JournalEntries
}

// add keeps e. A txid already kept is kept once, at its first time.
func (j *brc121Journal) add(e *brc121Entry) (bool, error) {
	j.mu.Lock()
	defer j.mu.Unlock()
	if _, ok := j.kept[e.TxID]; ok {
		return false, nil
	}
	if len(j.kept) >= maxBRC121JournalEntries {
		return false, errBRC121JournalFull
	}
	v, err := json.Marshal(e)
	if err != nil {
		return false, err
	}
	var at [8]byte
	binary.BigEndian.PutUint64(at[:], uint64(e.Kept))
	batch := new(leveldb.Batch)
	batch.Put(append(append([]byte{}, brc121EntryPrefix...), e.TxID...), v)
	batch.Put(append(append([]byte{}, brc121KeptPrefix...), e.TxID...), at[:])
	if err := j.db.Write(batch, brc121Sync); err != nil {
		return false, err
	}
	j.kept[e.TxID] = e.Kept
	return true, nil
}

// get loads the entry kept for txid.
func (j *brc121Journal) get(txid string) (*brc121Entry, error) {
	v, err := j.db.Get(append(append([]byte{}, brc121EntryPrefix...), txid...), nil)
	if err != nil {
		return nil, err
	}
	var e brc121Entry
	if err := json.Unmarshal(v, &e); err != nil {
		return nil, err
	}
	return &e, nil
}

// remove drops txid's entry, if one is kept, and preserves the write error so
// callers can surface journal durability failures operationally.
func (j *brc121Journal) remove(txid string) (bool, error) {
	j.mu.Lock()
	defer j.mu.Unlock()
	if _, ok := j.kept[txid]; !ok {
		return false, nil
	}
	batch := new(leveldb.Batch)
	batch.Delete(append(append([]byte{}, brc121EntryPrefix...), txid...))
	batch.Delete(append(append([]byte{}, brc121KeptPrefix...), txid...))
	if err := j.db.Write(batch, brc121Sync); err != nil {
		return false, err
	}
	delete(j.kept, txid)
	return true, nil
}

// has reports whether txid is kept.
func (j *brc121Journal) has(txid string) bool {
	j.mu.Lock()
	defer j.mu.Unlock()
	_, ok := j.kept[txid]
	return ok
}

func (j *brc121Journal) lookup(txid string) (*brc121Entry, bool, error) {
	j.mu.Lock()
	defer j.mu.Unlock()
	_, ok := j.kept[txid]
	if !ok {
		return nil, false, nil
	}
	e, err := j.get(txid)
	if err != nil {
		return nil, true, err
	}
	return e, true, nil
}

// markRecording is synced after a successful wallet absence check and
// before internalization. Older entries and failed wallet reads leave no
// evidence that a wallet-held transaction is eligible for recovery.
func (j *brc121Journal) markRecording(txid string) error {
	j.mu.Lock()
	defer j.mu.Unlock()
	e, err := j.get(txid)
	if err != nil || e.Recording {
		return err
	}
	e.Recording = true
	data, err := json.Marshal(e)
	if err != nil {
		return err
	}
	return j.db.Put(append(append([]byte{}, brc121EntryPrefix...), txid...), data, brc121Sync)
}

// stats is the number of entries and the age of the oldest at now.
func (j *brc121Journal) stats(now time.Time) (int, time.Duration) {
	j.mu.Lock()
	defer j.mu.Unlock()
	var oldest int64
	for _, at := range j.kept {
		if oldest == 0 || at < oldest {
			oldest = at
		}
	}
	if oldest == 0 {
		return len(j.kept), 0
	}
	return len(j.kept), now.Sub(time.Unix(oldest, 0))
}

func (j *brc121Journal) keptBefore(txid string, cutoff time.Time) bool {
	j.mu.Lock()
	defer j.mu.Unlock()
	at, kept := j.kept[txid]
	return kept && time.Unix(at, 0).Before(cutoff)
}

// due is the txids kept at or before cutoff, oldest first.
func (j *brc121Journal) due(cutoff time.Time) []string {
	j.mu.Lock()
	defer j.mu.Unlock()
	ids := make([]string, 0, len(j.kept))
	for id, at := range j.kept {
		if at <= cutoff.Unix() {
			ids = append(ids, id)
		}
	}
	sort.Slice(ids, func(a, b int) bool {
		if j.kept[ids[a]] != j.kept[ids[b]] {
			return j.kept[ids[a]] < j.kept[ids[b]]
		}
		return ids[a] < ids[b]
	})
	return ids
}

// keep records p in the journal. A full journal refuses it: that is counted,
// and logged at most once a minute.
func (b *brc121Gate) keep(ctx context.Context, p *brc121Payment) error {
	if kept, ok, err := b.journal.lookup(p.txid.String()); err != nil {
		return err
	} else if ok {
		if !kept.recoversRequest(p.binding) {
			return errBRC121BindingMismatch
		}
		return nil
	}
	if err := b.live.reserve(p.client); err != nil {
		return err
	}
	encrypted, err := b.wallet.Encrypt(ctx, sdk.EncryptArgs{
		EncryptionArgs: brc121JournalEncryption(p.txid.String()),
		Plaintext:      sdk.BytesList(p.sender.Compressed()),
	}, brc121Originator)
	if err != nil || encrypted == nil || len(encrypted.Ciphertext) == 0 {
		b.live.cancel(p.client)
		return errors.New("encrypt payment journal sender")
	}
	added, err := b.journal.add(&brc121Entry{
		TxID: p.txid.String(), Vout: p.vout, Nonce: p.nonce, Time: p.time,
		SenderCiphertext: base64.RawStdEncoding.EncodeToString(encrypted.Ciphertext),
		Satoshis:         p.sats, Price: p.price, BEEF: p.atomic, Kept: b.now().Unix(), Binding: p.binding, Generation: p.generation,
	})
	if !added {
		b.live.cancel(p.client)
		if err == nil {
			kept, ok, lookupErr := b.journal.lookup(p.txid.String())
			switch {
			case lookupErr != nil:
				err = lookupErr
			case !ok || !kept.recoversRequest(p.binding):
				err = errBRC121BindingMismatch
			}
		}
	}
	switch {
	case err == nil:
		if added {
			b.live.bind(p.txid.String(), p.client)
			b.counts.add(&b.counts.journaled)
		}
	case errors.Is(err, errBRC121JournalFull):
		b.counts.add(&b.counts.full)
		b.logFullOnce()
	default:
		b.logger.Error("BRC-121 journal write failed", "error_class", netguard.ErrorClass(err))
	}
	return err
}

func (b *brc121Gate) drop(txid string) { _ = b.dropSynced(txid) }

// dropSynced removes txid's journal entry with a synced delete and reports a
// failed delete (counted and logged once a minute). The entry then stays.
func (b *brc121Gate) dropSynced(txid string) error {
	remove := b.journal.remove
	if b.removeJournalEntry != nil {
		remove = b.removeJournalEntry
	}
	removed, err := remove(txid)
	if err != nil {
		b.logDeleteFailureOnce(txid, err)
		return err
	}
	if removed {
		b.live.release(txid)
	}
	return nil
}

// logDeleteFailureOnce counts every failed synced deletion and warns at most
// once a minute. The diagnostic carries a failure count and error class.
func (b *brc121Gate) logDeleteFailureOnce(txid string, err error) {
	b.counts.mu.Lock()
	b.counts.deleteFailures++
	now := b.now()
	due := now.Sub(b.counts.deleteFailureLogged) >= time.Minute
	if due {
		b.counts.deleteFailureLogged = now
	}
	failures := b.counts.deleteFailures
	b.counts.mu.Unlock()
	if due {
		b.logger.Warn("BRC-121 journal delete failed", "failures_so_far", failures, "error_class", netguard.ErrorClass(err))
	}
}

// logFullOnce logs that the journal is full, at most once a minute.
func (b *brc121Gate) logFullOnce() {
	b.counts.mu.Lock()
	now := b.now()
	due := now.Sub(b.counts.fullLogged) >= time.Minute
	if due {
		b.counts.fullLogged = now
	}
	full := b.counts.full
	b.counts.mu.Unlock()
	if due {
		b.logger.Warn("BRC-121 journal is full; a verified payment was not kept", "cap", maxBRC121JournalEntries, "refused_so_far", full)
	}
}
