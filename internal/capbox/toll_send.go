package capbox

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"errors"

	"github.com/syndtr/goleveldb/leveldb"
	"github.com/syndtr/goleveldb/leveldb/opt"
)

// SendPaid consumes a quote durably before delivering. The owner lock makes
// concurrent presentations of one quote admit at most one message. A toll
// send is delivered with the toll receipt the owner needs to internalize the
// output; a send with no toll carries none.
func (s *Store) SendPaid(req PaidSendRequest) (Receipt, error) {
	if err := CheckBody(req.Body); err != nil {
		return Receipt{}, err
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
	// The answer depends on this binding and the clock only, never on
	// whether a sweep has deleted it yet: a retired binding is unknown.
	var quote tollQuoteRecord
	if json.Unmarshal(raw, &quote) != nil || s.tollQuoteRetired(quote, s.now()) {
		return Receipt{}, ErrQuoteInvalid
	}
	if quote.Used {
		return Receipt{}, ErrQuoteUsed
	}
	if s.now() >= quote.ExpiresAt {
		return Receipt{}, ErrQuoteExpired
	}
	var toll *TollReceipt
	if quotedToll > 0 {
		if toll, err = tollReceiptFor(req, quote, quotedToll); err != nil {
			return Receipt{}, err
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
	if err := s.markBindingUsed(key, quote); err != nil {
		return Receipt{}, err
	}
	id, err := sink.Deliver(rec.Owner, rec.MessageBox, Sender(rec.ID), req.Body, toll)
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

// tollReceiptFor finds the output that pays the bound script at least the
// quoted toll, apart from the node-fee output, and builds the owner's
// receipt from it and the binding's key ID.
func tollReceiptFor(req PaidSendRequest, quote tollQuoteRecord, quotedToll uint64) (*TollReceipt, error) {
	if req.NodeFeeOutput < 0 || len(quote.Script) == 0 {
		return nil, ErrTollUnpaid
	}
	keyID, ok := tollKeyID([]byte(quote.KeyID))
	if !ok {
		return nil, ErrTollUnpaid
	}
	for _, out := range req.PaidOutputs {
		if out.Index == req.NodeFeeOutput || out.Satoshis < quotedToll || !bytes.Equal(out.Script, quote.Script) {
			continue
		}
		if txid, err := hex.DecodeString(req.TxID); err != nil || len(txid) != 32 {
			return nil, ErrTollUnpaid
		}
		return &TollReceipt{
			TxID: req.TxID, Vout: out.Index, Satoshis: out.Satoshis,
			DerivationPrefix: keyID.DerivationPrefix, DerivationSuffix: keyID.DerivationSuffix,
			SenderIdentityKey: anyoneIdentityKey(),
		}, nil
	}
	return nil, ErrTollUnpaid
}

// markBindingUsed writes the used binding, durably. A sweep may have retired
// and deleted it since it was read; the write is then refused, so a deleted
// binding is never brought back without its expiry-index key.
func (s *Store) markBindingUsed(key []byte, quote tollQuoteRecord) error {
	used, err := json.Marshal(quote)
	if err != nil {
		return err
	}
	s.bindMu.Lock()
	defer s.bindMu.Unlock()
	if ok, err := s.db.Has(key, nil); err != nil {
		return err
	} else if !ok {
		return ErrQuoteInvalid
	}
	return s.db.Put(key, used, &opt.WriteOptions{Sync: true})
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
