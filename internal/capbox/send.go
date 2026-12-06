package capbox

import (
	"encoding/json"
	"errors"
	"unicode/utf8"
)

// SendRequest is one send to a queue. Signature and Time are read only for a
// secure-on-first-use queue.
type SendRequest struct {
	ID        string
	Secret    string
	Body      []byte
	Signature []byte // BRC-77 signature bytes over SignedPreimage
	Time      string // the signed time, unix seconds
}

// Receipt is an accepted send.
type Receipt struct {
	MessageID string
}

type sinkHolder struct{ sink Sink }

type authorizationWork uint8

const (
	authorizationDecode authorizationWork = iota
	authorizationCompare
)

// SetSink installs where queue sends land. It is safe to call once at
// wiring, before the API serves.
func (s *Store) SetSink(sink Sink) { s.sink.Store(&sinkHolder{sink: sink}) }

// SetArrivalHook installs fn, called with the queue ID and its owner after a
// send is stored. It must not block: a send waits for it. Web push uses it.
func (s *Store) SetArrivalHook(fn func(queueID, owner string)) { s.arrival.Store(&fn) }

func (s *Store) currentSink() Sink {
	if holder := s.sink.Load(); holder != nil {
		return holder.sink
	}
	return nil
}

// dummyID and dummyOwner stand in for a malformed ID and an unknown box, so
// every refused send does the same lookups.
const (
	dummyID    = "00000000000000000000000000000000"
	dummyOwner = "020000000000000000000000000000000000000000000000000000000000000000"
)

// dummyRecord is decoded when no box is found. It has the shape of a fully
// rotated record, including the maximum number of secrets.
var dummyRecordValue = record{
	ID: dummyID, Kind: KindQueue, Owner: dummyOwner, Mode: ModeCapability, MessageBox: DefaultMessageBox,
	CreatedAt: 1, SecureFirstUse: true, BoundKeyHash: dummyHashHex,
	Secrets: []secretEntry{
		{Hash: dummyHashHex},
		{Hash: dummyHashHex, ValidUntil: 1},
		{Hash: dummyHashHex, ValidUntil: 1},
		{Hash: dummyHashHex, ValidUntil: 1},
	},
	RatePerMinute: DefaultBoxRatePerMinute, MaxMessages: DefaultBoxMaxMessages, MaxBytes: DefaultBoxMaxBytes,
}

var dummyRecord = func() []byte {
	raw, _ := json.Marshal(dummyRecordValue)
	return raw
}()

// CheckBody applies the body rules every send meets before any queue lookup:
// ErrBodyTooLarge above MaxBodyBytes, ErrBodyInvalid when empty or not UTF-8.
func CheckBody(body []byte) error {
	if len(body) > MaxBodyBytes {
		return ErrBodyTooLarge
	}
	if len(body) == 0 || !utf8.Valid(body) {
		return ErrBodyInvalid
	}
	return nil
}

// Send delivers one queue send to the owner's messagebox.
//
// Every send that names no box, a malformed ID, a revoked, expired or
// suspended box, a box of a suspended owner, or a wrong secret gets
// ErrRefused, after the same lookups, decode and constant-time comparison.
// Only then are the sender signature (secure-on-first-use), the rate and the
// quotas checked.
func (s *Store) Send(req SendRequest) (Receipt, error) {
	if err := CheckBody(req.Body); err != nil {
		return Receipt{}, err
	}
	lookup := req.ID
	if !validID(lookup) {
		lookup = dummyID
	}
	preLockRecord, _ := s.authorizationRecord(lookup)
	lock := s.ownerLock(preLockRecord.Owner)
	lock.Lock()
	defer lock.Unlock()
	// Authorize under the owner lock: a revoke, rotation or suspension that
	// landed since the owner lookup is honoured.
	rec, ok := s.authorize(req.ID, req.Secret)
	if !ok {
		return Receipt{}, ErrRefused
	}
	sink := s.currentSink()
	if sink == nil {
		return Receipt{}, ErrUnavailable
	}
	now := s.opts.Now()
	bind := ""
	if rec.SecureFirstUse {
		compressedKey, err := verifySenderSignature(rec.ID, req, now, s.opts.SignatureWindow)
		if err != nil {
			return Receipt{}, ErrSenderSignature
		}
		keyDigest, err := s.boundKeyDigest(rec.ID, compressedKey, rec.BoundKeyHash == "")
		if err != nil || (rec.BoundKeyHash != "" && !equalHex(rec.BoundKeyHash, keyDigest)) {
			return Receipt{}, ErrSenderSignature
		}
		if rec.BoundKeyHash == "" {
			bind = keyDigest
		}
	}
	if !s.limiter.allow(rec.ID, rec.RatePerMinute) {
		return Receipt{}, ErrRateLimited
	}
	sender := Sender(rec.ID)
	size := int64(len(req.Body))
	messages, bytes, err := sink.Usage(sender, rec.Owner)
	if err != nil {
		return Receipt{}, err
	}
	if messages+1 > int64(rec.MaxMessages) || bytes+size > rec.MaxBytes {
		return Receipt{}, ErrQueueFull
	}
	ownerBytes, err := s.ownerBytes(rec.Owner, sink)
	if err != nil {
		return Receipt{}, err
	}
	if ownerBytes+size > s.opts.OwnerMaxBytes {
		return Receipt{}, ErrQueueFull
	}
	if bind != "" {
		// The first valid send binds its key, before delivery: a send that
		// then fails on a messagebox quota leaves the same sender bound, and
		// it can retry.
		rec.BoundKeyHash = bind
		if err := s.putRecord(rec); err != nil {
			return Receipt{}, err
		}
	}
	id, err := sink.Deliver(rec.Owner, rec.MessageBox, sender, req.Body, nil)
	if errors.Is(err, ErrSinkFull) {
		return Receipt{}, ErrQueueFull
	}
	if err != nil {
		return Receipt{}, err
	}
	if hook := s.arrival.Load(); hook != nil && *hook != nil {
		(*hook)(rec.ID, rec.Owner)
	}
	s.emitHome(HomeEvent{Owner: rec.Owner, QueueMessageID: id})
	return Receipt{MessageID: id}, nil
}

// authorize runs the existence, state and secret checks with the same work
// on every path. ok is false for every refusal.
func (s *Store) authorize(id, secret string) (*record, bool) {
	presented := hashSecret(secret)
	wellFormed := validID(id)
	lookup := id
	if !wellFormed {
		lookup = dummyID
	}
	rec, found := s.authorizationRecord(lookup)
	now := s.now()
	matched := matchSecretWithHook(presented, rec.Secrets, now, func() { s.noteAuthorizationWork(authorizationCompare) })
	// State reads happen after all four comparisons and never short-circuit
	// them. A LevelDB hit still differs from a miss; queue IDs are 128 random
	// bits, so existence cannot be probed without already knowing the ID.
	boxSuspended := s.has(suspendBoxKey(lookup))
	ownerSuspended := s.has(suspendOwnerKey(rec.Owner))
	ok := found && wellFormed && matched && rec.Kind == KindQueue && rec.Mode == ModeCapability &&
		rec.live(now) && !boxSuspended && !ownerSuspended
	return rec, ok
}

// authorizationRecord performs one JSON decode on both hits and misses. A bad
// stored record fails closed and uses the already-built dummy value.
func (s *Store) authorizationRecord(id string) (*record, bool) {
	raw, err := s.db.Get(boxKey(id), nil)
	found := err == nil
	if !found {
		raw = dummyRecord
	}
	var rec record
	s.noteAuthorizationWork(authorizationDecode)
	if err := json.Unmarshal(raw, &rec); err != nil {
		found = false
		rec = dummyRecordValue
	}
	return &rec, found
}

func (s *Store) noteAuthorizationWork(work authorizationWork) {
	if s.testAuthWork != nil {
		s.testAuthWork(work)
	}
}

// ownerBytes is the bytes the owner's queues hold now, revoked ones included.
func (s *Store) ownerBytes(owner string, sink Sink) (int64, error) {
	recs, err := s.ownerRecords(owner)
	if err != nil {
		return 0, err
	}
	var total int64
	for _, rec := range recs {
		if rec.Kind != KindQueue {
			continue
		}
		_, bytes, err := sink.Usage(Sender(rec.ID), owner)
		if err != nil {
			return 0, err
		}
		total += bytes
	}
	return total, nil
}
