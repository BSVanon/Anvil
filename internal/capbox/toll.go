package capbox

// Paid queue tolls. A quote consumes one owner-published P2PKH locking script
// and durably binds it before returning. The node stores no key material and
// never tries to internalize the owner's output.

import (
	"bytes"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"unicode/utf8"

	bsvscript "github.com/bsv-blockchain/go-sdk/script"
	"github.com/syndtr/goleveldb/leveldb"
	"github.com/syndtr/goleveldb/leveldb/opt"
	"github.com/syndtr/goleveldb/leveldb/util"
)

const (
	// MaxTollSats is the maximum number of satoshis that can exist.
	MaxTollSats = uint64(2_100_000_000_000_000)
	// MaxTollScriptBytes is a defense-in-depth bound before the stricter
	// canonical P2PKH check. A P2PKH locking script is 25 bytes.
	MaxTollScriptBytes        = 100
	prefixTollQuote           = "tq/"
	tollQueueLimiterCapacity  = 4096
	tollClientLimiterCapacity = 1024
)

var (
	ErrTollScriptInvalid = errors.New("capbox: toll item is not a standard P2PKH locking script")
	ErrTollPoolEmpty     = errors.New("capbox: toll pool empty")
	ErrQuoteLimited      = errors.New("capbox: toll quote rate limited")
	ErrQuoteInvalid      = errors.New("capbox: toll quote invalid")
	ErrQuoteExpired      = errors.New("capbox: toll quote expired")
	ErrQuoteUsed         = errors.New("capbox: toll quote used")
	ErrTollUnpaid        = errors.New("capbox: toll output missing or underpaid")
)

type tollState struct {
	queue *rateLimiter
	ip    *rateLimiter
}

func (s *Store) initTolls() {
	s.tolls = tollState{
		queue: newRateLimiter(s.opts.Now, tollQueueLimiterCapacity),
		ip:    newRateLimiter(s.opts.Now, tollClientLimiterCapacity),
	}
}

type QuoteLimitedError struct{ RetryAfter int64 }

func (e *QuoteLimitedError) Error() string { return ErrQuoteLimited.Error() }
func (e *QuoteLimitedError) Unwrap() error { return ErrQuoteLimited }

// TollQuote is the public, one-use payment instruction for a paid queue.
type TollQuote struct {
	ID        string
	QueueID   string
	TollSats  uint64
	Script    []byte
	ExpiresAt int64
}

type tollQuoteRecord struct {
	Script    []byte `json:"script,omitempty"`
	ExpiresAt int64  `json:"expires_at"`
	Used      bool   `json:"used"`
}

func tollQuotePrefix(queue string) []byte { return []byte(prefixTollQuote + queue + "/") }
func tollQuoteKey(queue, quote string) []byte {
	return []byte(prefixTollQuote + queue + "/" + quote)
}

// Quote atomically takes a single-use toll script and stores its binding. A
// paid queue without an owner toll still gets a durable one-use quote.
func (s *Store) Quote(queue, client string) (TollQuote, error) {
	pre, ok, err := s.getRecord(queue)
	if err != nil {
		return TollQuote{}, err
	}
	if !ok || pre.Kind != KindQueue || pre.Mode != ModePaid || !pre.live(s.now()) ||
		s.has(suspendBoxKey(queue)) || s.has(suspendOwnerKey(pre.Owner)) {
		return TollQuote{}, ErrRefused
	}
	if ok, wait := s.tolls.ip.take(client, s.opts.TollQuotesPerIPPerMinute); !ok {
		return TollQuote{}, quoteLimited(wait)
	}
	if ok, wait := s.tolls.queue.take(queue, s.opts.TollQuotesPerMinute); !ok {
		return TollQuote{}, quoteLimited(wait)
	}
	lock := s.ownerLock(pre.Owner)
	lock.Lock()
	defer lock.Unlock()
	rec, ok, err := s.getRecord(queue)
	if err != nil {
		return TollQuote{}, err
	}
	if !ok || rec.Owner != pre.Owner || rec.Kind != KindQueue || rec.Mode != ModePaid || !rec.live(s.now()) ||
		s.has(suspendBoxKey(queue)) || s.has(suspendOwnerKey(rec.Owner)) {
		return TollQuote{}, ErrRefused
	}
	now := s.now()
	expires := now + int64(s.opts.TollQuoteTTL.Seconds())
	if expires <= now {
		expires = now + 1
	}
	batch := new(leveldb.Batch)
	s.pruneTollQuotes(batch, queue, now)
	var script []byte
	if rec.TollSats > 0 {
		pool, exists, getErr := s.getPool(rec.TollPoolID)
		if getErr != nil {
			return TollQuote{}, getErr
		}
		if !exists || pool.Owner != rec.Owner || s.poolSuspended(pool) {
			return TollQuote{}, ErrTollPoolEmpty
		}
		key, item, found, takeErr := s.firstTollItem(pool.ID)
		if takeErr != nil {
			return TollQuote{}, takeErr
		}
		if !found {
			return TollQuote{}, ErrTollPoolEmpty
		}
		if !s.validTollScript(item) {
			return TollQuote{}, ErrTollScriptInvalid
		}
		script = item
		batch.Delete(key)
	}
	quoteID, err := s.newTollQuoteID(queue, rec.TollSats)
	if err != nil {
		return TollQuote{}, err
	}
	binding, err := json.Marshal(tollQuoteRecord{Script: script, ExpiresAt: expires})
	if err != nil {
		return TollQuote{}, err
	}
	batch.Put(tollQuoteKey(queue, quoteID), binding)
	if err := s.commitPool(batch, rec.Owner, -int64(len(script)), true); err != nil {
		return TollQuote{}, err
	}
	return TollQuote{ID: quoteID, QueueID: queue, TollSats: rec.TollSats, Script: script, ExpiresAt: expires}, nil
}

func quoteLimited(waitDuration interface{ Seconds() float64 }) *QuoteLimitedError {
	seconds := int64(waitDuration.Seconds())
	if seconds < 1 {
		seconds = 1
	}
	return &QuoteLimitedError{RetryAfter: seconds}
}

func (s *Store) firstTollItem(pool string) (key, item []byte, ok bool, err error) {
	iter := s.db.NewIterator(util.BytesPrefix(poolItemPrefix(pool)), nil)
	defer iter.Release()
	if !iter.Next() {
		return nil, nil, false, iter.Error()
	}
	return append([]byte(nil), iter.Key()...), append([]byte(nil), iter.Value()...), true, nil
}

func (s *Store) newTollQuoteID(queue string, tollSats uint64) (string, error) {
	for {
		random, err := randomHex(IDBytes)
		if err != nil {
			return "", err
		}
		raw, err := hex.DecodeString(random)
		if err != nil {
			return "", err
		}
		// Bind the quoted amount without adding it to the private quote
		// record, whose fields stay script, expiry and used only.
		binary.BigEndian.PutUint64(raw[:8], tollSats)
		id := hex.EncodeToString(raw)
		if exists, err := s.db.Has(tollQuoteKey(queue, id), nil); err != nil {
			return "", err
		} else if !exists {
			return id, nil
		}
	}
}

func quotedTollSats(quoteID string) (uint64, bool) {
	if !validID(quoteID) {
		return 0, false
	}
	raw, err := hex.DecodeString(quoteID)
	if err != nil || len(raw) != IDBytes {
		return 0, false
	}
	return binary.BigEndian.Uint64(raw[:8]), true
}

func (s *Store) pruneTollQuotes(batch *leveldb.Batch, queue string, now int64) {
	iter := s.db.NewIterator(util.BytesPrefix(tollQuotePrefix(queue)), nil)
	defer iter.Release()
	for iter.Next() {
		var quote tollQuoteRecord
		if json.Unmarshal(iter.Value(), &quote) != nil || quote.Used || now >= quote.ExpiresAt {
			batch.Delete(append([]byte(nil), iter.Key()...))
		}
	}
}

// SendPaid consumes a quote durably before delivering. The owner lock makes
// concurrent presentations of one quote admit at most one message.
func (s *Store) SendPaid(req PaidSendRequest) (Receipt, error) {
	if len(req.Body) > MaxBodyBytes {
		return Receipt{}, ErrBodyTooLarge
	}
	if len(req.Body) == 0 || !utf8.Valid(req.Body) {
		return Receipt{}, ErrBodyInvalid
	}
	pre, ok, err := s.getRecord(req.ID)
	if err != nil {
		return Receipt{}, err
	}
	if !ok {
		return Receipt{}, ErrRefused
	}
	lock := s.ownerLock(pre.Owner)
	lock.Lock()
	defer lock.Unlock()
	rec, ok, err := s.getRecord(req.ID)
	if err != nil {
		return Receipt{}, err
	}
	if !ok || rec.Owner != pre.Owner || rec.Kind != KindQueue || rec.Mode != ModePaid || !rec.live(s.now()) ||
		s.has(suspendBoxKey(rec.ID)) || s.has(suspendOwnerKey(rec.Owner)) {
		return Receipt{}, ErrRefused
	}
	quotedToll, validQuoteID := quotedTollSats(req.QuoteID)
	if !validQuoteID || quotedToll > MaxTollSats {
		return Receipt{}, ErrQuoteInvalid
	}
	key := tollQuoteKey(rec.ID, req.QuoteID)
	raw, err := s.db.Get(key, nil)
	if errors.Is(err, leveldb.ErrNotFound) {
		return Receipt{}, ErrQuoteInvalid
	}
	if err != nil {
		return Receipt{}, err
	}
	var quote tollQuoteRecord
	if json.Unmarshal(raw, &quote) != nil {
		return Receipt{}, ErrQuoteInvalid
	}
	if quote.Used {
		return Receipt{}, ErrQuoteUsed
	}
	if s.now() >= quote.ExpiresAt {
		return Receipt{}, ErrQuoteExpired
	}
	if quotedToll > 0 {
		if req.NodeFeeOutput < 0 {
			return Receipt{}, ErrTollUnpaid
		}
		paid := false
		for _, out := range req.PaidOutputs {
			if out.Index != req.NodeFeeOutput && out.Satoshis >= quotedToll && bytes.Equal(out.Script, quote.Script) {
				paid = true
				break
			}
		}
		if len(quote.Script) == 0 || !paid {
			return Receipt{}, ErrTollUnpaid
		}
	}
	sink := s.currentSink()
	if sink == nil {
		return Receipt{}, ErrUnavailable
	}
	if !s.limiter.allow(rec.ID, rec.RatePerMinute) {
		return Receipt{}, ErrRateLimited
	}
	if err := s.checkPaidQueueQuota(rec, req.Body, sink); err != nil {
		return Receipt{}, err
	}
	quote.Used = true
	used, err := json.Marshal(quote)
	if err != nil {
		return Receipt{}, err
	}
	if err := s.db.Put(key, used, &opt.WriteOptions{Sync: true}); err != nil {
		return Receipt{}, err
	}
	id, err := sink.Deliver(rec.Owner, rec.MessageBox, Sender(rec.ID), req.Body)
	if errors.Is(err, ErrSinkFull) {
		return Receipt{}, ErrQueueFull
	}
	if err != nil {
		return Receipt{}, err
	}
	if hook := s.arrival.Load(); hook != nil && *hook != nil {
		(*hook)(rec.ID, rec.Owner)
	}
	return Receipt{MessageID: id}, nil
}

func (s *Store) checkPaidQueueQuota(rec *record, body []byte, sink Sink) error {
	sender := Sender(rec.ID)
	size := int64(len(body))
	messages, bytes, err := sink.Usage(sender, rec.Owner)
	if err != nil {
		return err
	}
	if messages+1 > int64(rec.MaxMessages) || bytes+size > rec.MaxBytes {
		return ErrQueueFull
	}
	ownerBytes, err := s.ownerBytes(rec.Owner, sink)
	if err != nil {
		return err
	}
	if ownerBytes+size > s.opts.OwnerMaxBytes {
		return ErrQueueFull
	}
	return nil
}

// QueueMode returns a queue's stored mode. It is used only to choose the
// already-registered public route's admission path.
func (s *Store) QueueMode(id string) string {
	rec, ok, err := s.getRecord(id)
	if err != nil || !ok || rec.Kind != KindQueue {
		return ""
	}
	return rec.Mode
}

// PaidQueueActive reports whether payment work may begin for this queue.
func (s *Store) PaidQueueActive(id string) bool {
	rec, ok, err := s.getRecord(id)
	return err == nil && ok && rec.Kind == KindQueue && rec.Mode == ModePaid && rec.live(s.now()) &&
		!s.has(suspendBoxKey(id)) && !s.has(suspendOwnerKey(rec.Owner))
}

func validTollScript(item []byte) bool {
	if len(item) == 0 || len(item) > MaxTollScriptBytes {
		return false
	}
	script := bsvscript.Script(item)
	return script.IsP2PKH()
}

func (s *Store) validTollScript(item []byte) bool {
	return validTollScript(item) && !bytes.Equal(item, s.opts.TollForbiddenScript)
}

// validateTollPool checks pool ownership and every already-published item
// before an owner can attach it to a paid queue. Callers hold the owner lock.
func (s *Store) validateTollPool(rec *record) error {
	if rec.TollSats == 0 {
		return nil
	}
	pool, err := s.ownedPool(rec.Owner, rec.TollPoolID)
	if err != nil || s.poolSuspended(pool) {
		return ErrInvalidOption
	}
	iter := s.db.NewIterator(util.BytesPrefix(poolItemPrefix(pool.ID)), nil)
	defer iter.Release()
	for iter.Next() {
		if !s.validTollScript(iter.Value()) {
			return ErrTollScriptInvalid
		}
	}
	return iter.Error()
}

// poolUsedForToll reports whether a live paid queue references pool. Callers
// hold the owner's lock.
func (s *Store) poolUsedForToll(owner, pool string) (bool, error) {
	recs, err := s.ownerRecords(owner)
	if err != nil {
		return false, err
	}
	for _, rec := range recs {
		if rec.Kind == KindQueue && rec.Mode == ModePaid && rec.TollSats > 0 && rec.TollPoolID == pool && rec.live(s.now()) {
			return true, nil
		}
	}
	return false, nil
}
