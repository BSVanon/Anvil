package messaging

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/BSVanon/Anvil/internal/envelope"
	"github.com/syndtr/goleveldb/leveldb"
)

var (
	privateHomeRecordPrefix    = []byte("ph:r:")
	privateHomeRevokedPrefix   = []byte("ph:v:")
	privateHomeAdmissionPrefix = []byte("ph:a:")
	privateHomeRoutePrefix     = []byte("ph:h:")
	privateHomeRevokeFloor     = []byte("ph:f:")
)

// PrivateHomeOptions controls the bounded private-home registry.
type PrivateHomeOptions struct {
	MaxMembers   int
	MaxTTL       int64
	AllowedHomes []string
	AllowAnyHome bool
	OwnIdentity  string
	Now          func() time.Time
}

// PrivateHomeAdmission durably binds a locally admitted claim to the
// revocation outpoint that authorized it.
type PrivateHomeAdmission struct {
	Member   string `json:"member"`
	IssuedAt int64  `json:"issuedAt"`
	Outpoint string `json:"outpoint"`
}

// PrivateHomeStore persists private claims in the message store database.
// Counters and expiry heaps are rebuilt once per process, then mutations are
// O(log n) apart from signature verification and the caller's batch size.
type PrivateHomeStore struct {
	messages       *Store
	verifier       *PrivateHomeVerifier
	maxMembers     int
	maxTTL         int64
	now            func() time.Time
	ownIdentity    string
	homePeerRefs   map[string]int
	requireOwnHome bool
	localFloor     envelope.EgressFloor

	initialized        bool
	claims             int
	ordinaryTombstones int
	activeIdentities   int
	primaryRecords     int
	revocations        int
	expirations        privateHomeExpiryHeap
	ordinaryExpiries   privateHomeExpiryHeap
	onFullScan         func()
	onAdmissionRemoved func(string)
	onRecordChanged    func(string, int64)
}

func NewPrivateHomeStore(messages *Store, opts PrivateHomeOptions) *PrivateHomeStore {
	now := opts.Now
	if now == nil {
		now = time.Now
	}
	if opts.MaxMembers < 1 {
		opts.MaxMembers = 1
	}
	return &PrivateHomeStore{
		messages: messages, verifier: newPrivateHomeVerifierWithPolicy(opts.MaxTTL, opts.AllowedHomes, opts.AllowAnyHome, now),
		maxMembers: opts.MaxMembers, maxTTL: opts.MaxTTL, now: now,
		ownIdentity:  strings.ToLower(opts.OwnIdentity),
		homePeerRefs: make(map[string]int), requireOwnHome: opts.AllowAnyHome,
		localFloor: func() envelope.EgressFloor {
			if opts.AllowAnyHome {
				return envelope.EgressPublicOK
			}
			return envelope.EgressMembersOnly
		}(),
	}
}

// Validate verifies a record without changing persistent state.
func (s *PrivateHomeStore) Validate(ctx context.Context, record PrivateHomeRecord) error {
	if s == nil || s.verifier == nil {
		return errors.New("private home store unavailable")
	}
	return s.verifier.Validate(ctx, record)
}

// Apply verifies and stores a newer signed claim or release.
func (s *PrivateHomeStore) Apply(ctx context.Context, record PrivateHomeRecord) error {
	record.EgressFloor = normalizePrivateHomeFloor(record.EgressFloor, s.localFloor)
	return s.applyOne(ctx, record, nil, nil)
}

// ApplyAdmitted stores a local claim with the certificate admission that
// authorized it. A release removes any earlier binding.
func (s *PrivateHomeStore) ApplyAdmitted(ctx context.Context, record PrivateHomeRecord, outpoint string) error {
	record.EgressFloor = normalizePrivateHomeFloor(record.EgressFloor, s.localFloor)
	binding := &PrivateHomeAdmission{Member: record.Member, IssuedAt: record.IssuedAt, Outpoint: outpoint}
	return s.applyOne(ctx, record, binding, nil)
}

// ApplyLocal validates once, checks live gateway compatibility, and persists an
// optional certificate admission binding. A nil outpoint means certgate is off;
// a non-nil pointer to an empty string is an unrevocable admission.
func (s *PrivateHomeStore) ApplyLocal(ctx context.Context, record PrivateHomeRecord, outpoint *string, compatible func([]string) bool) error {
	record.EgressFloor = normalizePrivateHomeFloor(record.EgressFloor, s.localFloor)
	var binding *PrivateHomeAdmission
	if outpoint != nil {
		binding = &PrivateHomeAdmission{Member: record.Member, IssuedAt: record.IssuedAt, Outpoint: *outpoint}
	}
	return s.applyOne(ctx, record, binding, compatible)
}

func (s *PrivateHomeStore) applyOne(ctx context.Context, record PrivateHomeRecord, binding *PrivateHomeAdmission, compatible func([]string) bool) error {
	if s == nil || s.messages == nil {
		return errors.New("private home store unavailable")
	}
	if err := s.Validate(ctx, record); err != nil {
		return err
	}
	if record.Kind == PrivateHomeClaim && s.requireOwnHome && !containsPrivateHome(record.Homes, s.ownIdentity) {
		return invalidPrivateHome("this node is not a named home")
	}
	if record.Kind == PrivateHomeClaim && compatible != nil && !compatible(record.Homes) {
		return ErrPrivateHomeIncompatible
	}
	s.messages.writeMu.Lock()
	defer s.messages.writeMu.Unlock()
	if err := s.prepareLocked(); err != nil {
		return err
	}
	batch := new(leveldb.Batch)
	pending := &privateHomeBatchState{deleted: make(map[string]struct{})}
	if err := s.applySignedLocked(record, binding, batch, pending); err != nil {
		return err
	}
	if err := s.messages.db.Write(batch, nil); err != nil {
		s.initialized = false
		return fmt.Errorf("store private home record: %w", err)
	}
	if record.Kind != PrivateHomeClaim || binding == nil {
		s.notifyAdmissionRemoved(record.Member)
	}
	for member := range pending.deleted {
		s.notifyRecordChanged(member, 0)
	}
	s.notifyRecord(record)
	if err := s.compactExpiryHeapsLocked(); err != nil {
		s.initialized = false
		return err
	}
	return nil
}

// ApplyBatch validates a control page outside the writer lock, then applies it
// with one expiry pass and one LevelDB batch. Results align with records.
func (s *PrivateHomeStore) ApplyBatch(ctx context.Context, records []PrivateHomeRecord) []error {
	results := make([]error, len(records))
	latest := make(map[string]int, len(records))
	for i, record := range records {
		record.EgressFloor = normalizePrivateHomeFloor(record.EgressFloor, envelope.EgressMembersOnly)
		records[i] = record
		if err := s.Validate(ctx, record); err != nil {
			results[i] = err
			continue
		}
		if previous, ok := latest[record.Member]; ok {
			if records[previous].IssuedAt >= record.IssuedAt {
				results[i] = ErrPrivateHomeStale
				continue
			}
			results[previous] = ErrPrivateHomeStale
		}
		latest[record.Member] = i
	}
	if s == nil || s.messages == nil {
		return fillPrivateHomeErrors(results, errors.New("private home store unavailable"))
	}

	s.messages.writeMu.Lock()
	defer s.messages.writeMu.Unlock()
	if err := s.prepareLocked(); err != nil {
		return fillPrivateHomeErrors(results, err)
	}
	batch := new(leveldb.Batch)
	pending := &privateHomeBatchState{deleted: make(map[string]struct{}), protected: latest}
	accepted := 0
	for i, record := range records {
		if results[i] == nil {
			results[i] = s.applySignedLocked(record, nil, batch, pending)
			if results[i] == nil {
				accepted++
			}
		}
	}
	if accepted == 0 {
		return results
	}
	if err := s.messages.db.Write(batch, nil); err != nil {
		s.initialized = false
		return fillPrivateHomeErrors(results, fmt.Errorf("store private home record: %w", err))
	}
	for i, record := range records {
		if results[i] == nil {
			s.notifyAdmissionRemoved(record.Member)
			s.notifyRecord(record)
		}
	}
	for member := range pending.deleted {
		s.notifyRecordChanged(member, 0)
	}
	if err := s.compactExpiryHeapsLocked(); err != nil {
		s.initialized = false
		return fillPrivateHomeErrors(results, err)
	}
	return results
}

func fillPrivateHomeErrors(results []error, err error) []error {
	for i := range results {
		if results[i] == nil {
			results[i] = err
		}
	}
	return results
}

type privateHomeBatchState struct {
	deleted   map[string]struct{}
	protected map[string]int
}

func (s *PrivateHomeStore) applySignedLocked(record PrivateHomeRecord, binding *PrivateHomeAdmission, batch *leveldb.Batch, pending *privateHomeBatchState) error {
	old, exists, err := s.recordLocked(record.Member)
	if err != nil {
		return err
	}
	if exists && record.IssuedAt <= old.IssuedAt {
		return ErrPrivateHomeStale
	}
	cutoff, revoked, err := s.revocationLocked(record.Member)
	if err != nil {
		return err
	}
	if revoked && record.IssuedAt <= cutoff {
		return ErrPrivateHomeStale
	}
	if record.Kind == PrivateHomeClaim && (!exists || old.Kind != PrivateHomeClaim) {
		if s.claims >= s.maxMembers || s.revocations >= s.maxMembers {
			return ErrPrivateHomeLimit
		}
	}
	newOrdinary := record.Kind == PrivateHomeRelease && (!exists || old.Kind != PrivateHomeRelease || old.Signature == "")
	for newOrdinary && s.ordinaryTombstones >= s.maxMembers {
		if err := s.evictOldestOrdinaryLocked(batch, record.Member, pending); err != nil {
			return err
		}
	}

	s.accountRecordRemovalLocked(old, exists, revoked)
	if !exists {
		s.primaryRecords++
	}
	batch.Delete(privateHomeRecordKey(record.Member))
	batch.Delete(privateHomeAdmissionKey(record.Member))
	raw, err := json.Marshal(record)
	if err != nil {
		return err
	}
	batch.Put(privateHomeRecordKey(record.Member), raw)
	if record.Kind == PrivateHomeClaim {
		prior, routeErr := s.RoutingHomesWithFloor(record.Member)
		if routeErr != nil {
			return routeErr
		}
		route, routeErr := s.boundedPrivateHomeRouteLocked(record, prior)
		if routeErr != nil {
			return routeErr
		}
		routeRaw, marshalErr := json.Marshal(route)
		if marshalErr != nil {
			return marshalErr
		}
		batch.Put(privateHomeRouteKey(record.Member), routeRaw)
	}
	s.accountRecordAdditionLocked(record, revoked)
	s.pushRecordExpiry(record)
	if record.Kind == PrivateHomeClaim && binding != nil {
		binding.Member, binding.IssuedAt = record.Member, record.IssuedAt
		rawBinding, err := json.Marshal(binding)
		if err != nil {
			return err
		}
		batch.Put(privateHomeAdmissionKey(record.Member), rawBinding)
	}
	return nil
}

// Current returns the member's live claim. Releases and expired claims are absent.
func (s *PrivateHomeStore) Current(member string) (PrivateHomeRecord, bool, error) {
	if s == nil || s.messages == nil || len(member) != 66 {
		return PrivateHomeRecord{}, false, nil
	}
	s.messages.writeMu.Lock()
	defer s.messages.writeMu.Unlock()
	if err := s.prepareLocked(); err != nil {
		return PrivateHomeRecord{}, false, err
	}
	record, ok, err := s.recordLocked(strings.ToLower(member))
	if err != nil || !ok || record.Kind != PrivateHomeClaim || s.recordExpiry(record) <= s.now().Unix() {
		return PrivateHomeRecord{}, false, err
	}
	return record, true, nil
}

// Count returns the number of current live claims, excluding releases.
func (s *PrivateHomeStore) Count() int {
	if s == nil || s.messages == nil {
		return 0
	}
	s.messages.writeMu.Lock()
	defer s.messages.writeMu.Unlock()
	if s.prepareLocked() != nil {
		return 0
	}
	return s.claims
}

func (s *PrivateHomeStore) recordLocked(member string) (PrivateHomeRecord, bool, error) {
	raw, err := s.messages.db.Get(privateHomeRecordKey(member), nil)
	if errors.Is(err, leveldb.ErrNotFound) {
		return PrivateHomeRecord{}, false, nil
	}
	if err != nil {
		return PrivateHomeRecord{}, false, fmt.Errorf("read private home record: %w", err)
	}
	var record PrivateHomeRecord
	if err := json.Unmarshal(raw, &record); err != nil {
		return PrivateHomeRecord{}, false, fmt.Errorf("decode private home record: %w", err)
	}
	record.EgressFloor = normalizePrivateHomeFloor(record.EgressFloor, envelope.EgressMembersOnly)
	return record, true, nil
}

func normalizePrivateHomeFloor(floor, fallback envelope.EgressFloor) envelope.EgressFloor {
	if floor == envelope.EgressPublicOK || floor == envelope.EgressMembersOnly {
		return floor
	}
	if fallback == envelope.EgressPublicOK || fallback == envelope.EgressMembersOnly {
		return fallback
	}
	return envelope.EgressMembersOnly
}

func mergePrivateHomeFloor(first, second envelope.EgressFloor) envelope.EgressFloor {
	if first == envelope.EgressMembersOnly || second == envelope.EgressMembersOnly {
		return envelope.EgressMembersOnly
	}
	return normalizePrivateHomeFloor(first, second)
}
