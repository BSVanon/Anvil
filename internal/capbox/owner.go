package capbox

import (
	"time"
	"unicode/utf8"
)

// QueueOptions are the owner's per-queue options. A nil field keeps the
// current value (or the node default at create).
type QueueOptions struct {
	Mode           *string `json:"mode,omitempty"` // create only
	MessageBox     *string `json:"message_box,omitempty"`
	ExpiresAt      *int64  `json:"expires_at,omitempty"` // unix seconds; 0 = never
	RatePerMinute  *int    `json:"rate_per_minute,omitempty"`
	MaxMessages    *int    `json:"max_messages,omitempty"`
	MaxBytes       *int64  `json:"max_bytes,omitempty"`
	SecureFirstUse *bool   `json:"secure_first_use,omitempty"`
	TollSats       *uint64 `json:"toll_sats,omitempty"`
	TollPoolID     *string `json:"toll_pool_id,omitempty"`
}

// QueueView is what the owner sees of one of their queues. It never holds a
// secret, a secret hash or a bound key.
type QueueView struct {
	ID              string `json:"id"`
	Kind            string `json:"kind"`
	Mode            string `json:"mode"`
	Sender          string `json:"sender"`
	MessageBox      string `json:"message_box"`
	CreatedAt       int64  `json:"created_at"`
	ExpiresAt       int64  `json:"expires_at,omitempty"`
	RevokedAt       int64  `json:"revoked_at,omitempty"`
	Expired         bool   `json:"expired"`
	Suspended       bool   `json:"suspended"`
	RatePerMinute   int    `json:"rate_per_minute"`
	MaxMessages     int    `json:"max_messages"`
	MaxBytes        int64  `json:"max_bytes"`
	SecureFirstUse  bool   `json:"secure_first_use"`
	SenderBound     bool   `json:"sender_bound"`
	TollSats        uint64 `json:"toll_sats,omitempty"`
	TollPoolID      string `json:"toll_pool_id,omitempty"`
	PreviousValidTo int64  `json:"previous_secret_valid_until,omitempty"`
	StoredMessages  int64  `json:"stored_messages"`
	StoredBytes     int64  `json:"stored_bytes"`
}

// Create makes a queue for owner and returns it with its secret. The secret
// is returned once and never stored.
func (s *Store) Create(owner string, opts QueueOptions) (QueueView, string, error) {
	if !validOwner(owner) {
		return QueueView{}, "", ErrInvalidOwner
	}
	mode := ModeCapability
	if opts.Mode != nil {
		switch *opts.Mode {
		case "", ModeCapability:
		case ModePaid:
			mode = ModePaid
		default:
			return QueueView{}, "", ErrInvalidOption
		}
	}
	now := s.now()
	rec := &record{
		Kind: KindQueue, Owner: owner, Mode: mode, MessageBox: s.opts.DefaultMessageBox, CreatedAt: now,
		HomeVersion:   1,
		HomeFloor:     homeFloorPointer(s.currentHomeFloor(owner)),
		RatePerMinute: s.opts.BoxRatePerMinute, MaxMessages: s.opts.BoxMaxMessages, MaxBytes: s.opts.BoxMaxBytes,
	}
	if err := s.applyOptions(rec, opts, now); err != nil {
		return QueueView{}, "", err
	}
	lock := s.ownerLock(owner)
	lock.Lock()
	defer lock.Unlock()
	if s.has(suspendOwnerKey(owner)) {
		return QueueView{}, "", ErrOwnerSuspended
	}
	held, err := s.purgeOwner(owner, now)
	if err != nil {
		return QueueView{}, "", err
	}
	pending, err := s.countPendingHomeDeletes(owner, KindQueue)
	if err != nil {
		return QueueView{}, "", err
	}
	if countKind(held, KindQueue)+pending >= s.opts.MaxBoxesPerOwner {
		return QueueView{}, "", ErrBoxLimit
	}
	if err := s.validateTollPool(rec); err != nil {
		return QueueView{}, "", err
	}
	for {
		id, err := newID()
		if err != nil {
			return QueueView{}, "", err
		}
		if _, exists, err := s.getRecord(id); err != nil {
			return QueueView{}, "", err
		} else if !exists {
			rec.ID = id
			break
		}
	}
	secret := ""
	if rec.Mode == ModeCapability {
		secret, err = newSecret()
		if err != nil {
			return QueueView{}, "", err
		}
		rec.Secrets = []secretEntry{{Hash: hashHex(secret)}}
	}
	if err := s.putRecord(rec); err != nil {
		return QueueView{}, "", err
	}
	s.emitHomeSetup(rec)
	return s.view(rec, now), secret, nil
}

// Rotate issues a new secret. The replaced one stays valid for the rotation
// grace window; validUntil is its end (unix seconds).
func (s *Store) Rotate(owner, id string) (secret string, validUntil int64, err error) {
	lock := s.ownerLock(owner)
	lock.Lock()
	defer lock.Unlock()
	rec, err := s.ownedLive(owner, id)
	if err != nil {
		return "", 0, err
	}
	if rec.Mode != ModeCapability {
		return "", 0, ErrInvalidOption
	}
	now := s.now()
	rec.Secrets = pruneSecrets(rec.Secrets, now)
	if len(rec.Secrets) >= maxSecretsPerBox {
		return "", 0, &RotationLimitError{RetryAfter: nextSecretExpiry(rec.Secrets, now)}
	}
	secret, err = newSecret()
	if err != nil {
		return "", 0, err
	}
	validUntil = now + int64(s.opts.RotationGrace.Seconds())
	old := make([]secretEntry, 0, len(rec.Secrets))
	for _, entry := range rec.Secrets {
		if entry.ValidUntil == 0 {
			entry.ValidUntil = validUntil
		}
		old = append(old, entry)
	}
	rec.Secrets = append([]secretEntry{{Hash: hashHex(secret)}}, old...)
	rec.HomeVersion++
	if err := s.putRecord(rec); err != nil {
		return "", 0, err
	}
	s.emitHomeSetup(rec)
	return secret, validUntil, nil
}

func nextSecretExpiry(secrets []secretEntry, now int64) time.Duration {
	var earliest int64
	for _, entry := range secrets {
		if entry.ValidUntil > now && (earliest == 0 || entry.ValidUntil < earliest) {
			earliest = entry.ValidUntil
		}
	}
	if earliest == 0 {
		return 0
	}
	return time.Duration(earliest-now) * time.Second
}

// Revoke ends a queue at once: every secret stops working. The record stays
// (with no secrets) until the queue's stored messages are acknowledged or
// expire, so it keeps counting against the owner's quotas until then.
func (s *Store) Revoke(owner, id string) error {
	lock := s.ownerLock(owner)
	lock.Lock()
	defer lock.Unlock()
	rec, err := s.ownedLive(owner, id)
	if err != nil {
		return err
	}
	rec.RevokedAt = s.now()
	rec.Secrets = nil
	rec.BoundKeyHash = ""
	rec.HomeVersion++
	if err := s.retireRecord(rec); err != nil {
		return err
	}
	s.emitHomeSetup(rec)
	return nil
}

// Update changes a live queue's options.
func (s *Store) Update(owner, id string, opts QueueOptions) (QueueView, error) {
	if opts.Mode != nil {
		return QueueView{}, ErrInvalidOption
	}
	lock := s.ownerLock(owner)
	lock.Lock()
	defer lock.Unlock()
	rec, err := s.ownedLive(owner, id)
	if err != nil {
		return QueueView{}, err
	}
	now := s.now()
	if err := s.applyOptions(rec, opts, now); err != nil {
		return QueueView{}, err
	}
	rec.HomeVersion++
	if err := s.validateTollPool(rec); err != nil {
		return QueueView{}, err
	}
	if err := s.putRecord(rec); err != nil {
		return QueueView{}, err
	}
	s.emitHomeSetup(rec)
	return s.view(rec, now), nil
}

// List returns the owner's queues, dropping revoked or expired ones that
// hold no messages any more.
func (s *Store) List(owner string) ([]QueueView, error) {
	if !validOwner(owner) {
		return nil, ErrInvalidOwner
	}
	lock := s.ownerLock(owner)
	lock.Lock()
	defer lock.Unlock()
	now := s.now()
	held, err := s.purgeOwner(owner, now)
	if err != nil {
		return nil, err
	}
	out := make([]QueueView, 0, len(held))
	for _, rec := range held {
		if rec.Kind != KindQueue {
			continue
		}
		out = append(out, s.view(rec, now))
	}
	return out, nil
}

// ownedLive returns the owner's live record id, or ErrNotFound when it is
// not theirs, revoked or expired. Callers hold the owner lock.
func (s *Store) ownedLive(owner, id string) (*record, error) {
	if !validOwner(owner) || !validID(id) {
		return nil, ErrNotFound
	}
	rec, ok, err := s.getRecord(id)
	if err != nil {
		return nil, err
	}
	if !ok || rec.Kind != KindQueue || rec.Owner != owner || !rec.live(s.now()) {
		return nil, ErrNotFound
	}
	return rec, nil
}

// purgeOwner deletes the owner's revoked or expired records that hold no
// messages, and returns the records still held. Callers hold the owner lock.
func (s *Store) purgeOwner(owner string, now int64) ([]*record, error) {
	recs, err := s.ownerRecords(owner)
	if err != nil {
		return nil, err
	}
	sink := s.currentSink()
	held := recs[:0]
	for _, rec := range recs {
		if !rec.live(now) && sink != nil {
			if messages, _, err := sink.Usage(Sender(rec.ID), owner); err == nil && messages == 0 {
				if err := s.deleteRecord(rec); err != nil {
					return nil, err
				}
				continue
			}
		}
		held = append(held, rec)
	}
	return held, nil
}

// applyOptions validates opts against the node ceilings and applies them.
func (s *Store) applyOptions(rec *record, opts QueueOptions, now int64) error {
	if opts.MessageBox != nil {
		if !validMessageBox(*opts.MessageBox) {
			return ErrInvalidOption
		}
		rec.MessageBox = *opts.MessageBox
	}
	if opts.ExpiresAt != nil {
		if *opts.ExpiresAt != 0 && *opts.ExpiresAt <= now {
			return ErrInvalidOption
		}
		rec.ExpiresAt = *opts.ExpiresAt
	}
	if opts.RatePerMinute != nil {
		if *opts.RatePerMinute < 1 || *opts.RatePerMinute > s.opts.BoxRatePerMinute {
			return ErrInvalidOption
		}
		rec.RatePerMinute = *opts.RatePerMinute
	}
	if opts.MaxMessages != nil {
		if *opts.MaxMessages < 1 || *opts.MaxMessages > s.opts.BoxMaxMessages {
			return ErrInvalidOption
		}
		rec.MaxMessages = *opts.MaxMessages
	}
	if opts.MaxBytes != nil {
		if *opts.MaxBytes < 1 || *opts.MaxBytes > s.opts.BoxMaxBytes {
			return ErrInvalidOption
		}
		rec.MaxBytes = *opts.MaxBytes
	}
	if opts.SecureFirstUse != nil {
		if *opts.SecureFirstUse && rec.Mode == ModePaid {
			return ErrSecureFirstUsePay
		}
		if *opts.SecureFirstUse != rec.SecureFirstUse {
			// Turning it on starts unbound; turning it off forgets the binding.
			rec.BoundKeyHash = ""
		}
		rec.SecureFirstUse = *opts.SecureFirstUse
	}
	if opts.TollSats != nil {
		rec.TollSats = *opts.TollSats
		if rec.TollSats == 0 {
			rec.TollPoolID = ""
		}
	}
	if opts.TollPoolID != nil {
		rec.TollPoolID = *opts.TollPoolID
	}
	if rec.Mode != ModePaid && (rec.TollSats != 0 || rec.TollPoolID != "") {
		return ErrInvalidOption
	}
	if rec.TollSats > MaxTollSats || (rec.TollSats == 0) != (rec.TollPoolID == "") {
		return ErrInvalidOption
	}
	return nil
}

// validMessageBox applies the messagebox's own rule for a box name:
// non-empty, at most 128 bytes, valid UTF-8, no control characters.
func validMessageBox(box string) bool {
	if box == "" || len(box) > MaxMessageBoxBytes || !utf8.ValidString(box) {
		return false
	}
	for i := 0; i < len(box); i++ {
		if box[i] < 0x20 || box[i] == 0x7f {
			return false
		}
	}
	return true
}

// view builds the owner's view of rec, with its current usage.
func (s *Store) view(rec *record, now int64) QueueView {
	v := QueueView{
		ID: rec.ID, Kind: rec.Kind, Mode: rec.Mode, Sender: Sender(rec.ID), MessageBox: rec.MessageBox,
		CreatedAt: rec.CreatedAt, ExpiresAt: rec.ExpiresAt, RevokedAt: rec.RevokedAt, Expired: rec.expired(now),
		Suspended:     s.has(suspendBoxKey(rec.ID)) || s.has(suspendOwnerKey(rec.Owner)),
		RatePerMinute: rec.RatePerMinute, MaxMessages: rec.MaxMessages, MaxBytes: rec.MaxBytes,
		SecureFirstUse: rec.SecureFirstUse, SenderBound: rec.BoundKeyHash != "",
		TollSats: rec.TollSats, TollPoolID: rec.TollPoolID,
	}
	for _, entry := range rec.Secrets {
		if entry.ValidUntil > now && entry.ValidUntil > v.PreviousValidTo {
			v.PreviousValidTo = entry.ValidUntil
		}
	}
	if sink := s.currentSink(); sink != nil {
		if messages, bytes, err := sink.Usage(Sender(rec.ID), rec.Owner); err == nil {
			v.StoredMessages, v.StoredBytes = messages, bytes
		}
	}
	return v
}
