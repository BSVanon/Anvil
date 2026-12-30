// Package federation provides Anvil's canonical BRC-88 federation
// surface. It wraps `bsv-blockchain/go-overlay-discovery-services`'s
// SHIP/SLAP topic managers, lookup services, and WalletAdvertiser —
// the canonical Go reference implementations — with Anvil-specific
// LevelDB storage so we don't depend on MongoDB.
//
// Canonical adoption strategy:
//
//   - SHIP topic manager + lookup service: go-overlay-discovery-services/pkg/ship
//   - SLAP topic manager + lookup service: go-overlay-discovery-services/pkg/slap
//   - WalletAdvertiser:                    go-overlay-discovery-services/pkg/advertiser
//   - Default SHIP/SLAP tracker URLs:      go-sdk/overlay/lookup.DEFAULT_SLAP_TRACKERS
//   - LookupResolver:                      go-sdk/overlay/lookup.NewLookupResolver
//
// Anvil contributes:
//
//   - SHIPStorage / SLAPStorage implementations of the canonical
//     ship.StorageInterface and slap.StorageInterface, backed by
//     Anvil's existing LevelDB instance (sub-prefixes lk_ship: and
//     lk_slap:). MongoDB is the canonical package's default backend,
//     not its contract.
//   - cmd/anvil/main.go wiring that injects all of the above into the
//     v3engine.Config (Advertiser, SyncConfiguration, SHIPTrackers,
//     SLAPTrackers, LookupResolver, Broadcaster).
//
// The configured federation components provide advertising, peer discovery,
// transaction propagation, and SHIP/SLAP lookup over this storage.
package federation

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sync"

	"github.com/BSVanon/Anvil/internal/overlay/overlayctx"
	"github.com/BSVanon/Anvil/internal/overlay/storage"
	"github.com/bsv-blockchain/go-overlay-discovery-services/pkg/types"
	"github.com/syndtr/goleveldb/leveldb"
	"github.com/syndtr/goleveldb/leveldb/util"
)

// LevelDB key prefixes for SHIP/SLAP records. Records are stored as
// JSON-encoded SHIPRecord / SLAPRecord values keyed by outpoint
// (txid:vout). All filtering and pagination happens via prefix iteration
// + in-memory predicate evaluation: SHIP/SLAP record sets are O(low
// hundreds) per overlay node in practice, so a full-scan filter is
// simpler and cheaper than per-attribute index maintenance.
const (
	shipRecordPrefix = "lk_ship:rec:"
	slapRecordPrefix = "lk_slap:rec:"
)

// Serialize the existence check and write for discovery records.
var discoveryRecordsMu sync.Mutex

// SHIPStorage implements ship.StorageInterface from
// github.com/bsv-blockchain/go-overlay-discovery-services/pkg/ship over
// Anvil's LevelDB. Drop-in alternative to the canonical MongoDB-backed
// ship.NewStorage; the canonical ship.LookupService + ship.TopicManager
// accept any StorageInterface implementation.
type SHIPStorage struct {
	advertisementActions sync.Mutex
	db                   *leveldb.DB
}

// SHIPHost identifies an advertised topic host.
type SHIPHost struct {
	IdentityKey, Domain string
}

// NewSHIPStorage constructs a LevelDB-backed SHIP storage adapter
// against an existing LevelDB handle (Anvil's overlay directory).
func NewSHIPStorage(db *leveldb.DB) *SHIPStorage {
	return &SHIPStorage{db: db}
}

// shipKey builds the LevelDB key for a SHIP record by outpoint.
// Keying by outpoint guarantees one record per UTXO, mirroring the
// canonical MongoDB schema's compound (txid, outputIndex) primary key.
func shipKey(txid string, outputIndex int) []byte {
	return []byte(fmt.Sprintf("%s%s:%d", shipRecordPrefix, txid, outputIndex))
}

// StoreSHIPRecord persists a SHIP record. Called by the canonical
// ship.TopicManager when admitting a new tm_ship output.
func (s *SHIPStorage) StoreSHIPRecord(ctx context.Context, txid string, outputIndex int, identityKey, domain, topic string) error {
	discoveryRecordsMu.Lock()
	defer discoveryRecordsMu.Unlock()
	if allowed, err := overlayctx.CheckReplayAdmission(ctx); err != nil || !allowed {
		return err
	}
	key := shipKey(txid, outputIndex)
	exists, err := storage.ReadResult(s.db.Has(key, nil))
	if err != nil {
		return fmt.Errorf("federation: check SHIP record: %w", err)
	}
	if exists {
		return nil
	}
	rec := types.SHIPRecord{
		Txid:        txid,
		OutputIndex: outputIndex,
		IdentityKey: identityKey,
		Domain:      domain,
		Topic:       topic,
		CreatedAt:   clock(),
	}
	body, err := json.Marshal(rec)
	if err != nil {
		return fmt.Errorf("federation: marshal SHIP record: %w", err)
	}
	if err := s.db.Put(key, body, nil); err != nil {
		return fmt.Errorf("federation: store SHIP record: %w", err)
	}
	return nil
}

// DeleteSHIPRecord removes a SHIP record. Called by the canonical
// ship.TopicManager when a tm_ship output gets spent (advertisement
// revocation).
func (s *SHIPStorage) DeleteSHIPRecord(_ context.Context, txid string, outputIndex int) error {
	discoveryRecordsMu.Lock()
	defer discoveryRecordsMu.Unlock()
	key := shipKey(txid, outputIndex)
	if exists, err := storage.ReadResult(s.db.Has(key, nil)); err != nil || !exists {
		return err
	}
	if err := s.db.Delete(key, nil); err != nil {
		return fmt.Errorf("federation: delete SHIP record: %w", err)
	}
	return nil
}

// FindRecord returns UTXOReferences matching the SHIP query filters.
// Pagination + sorting honor the canonical contract.
func (s *SHIPStorage) FindRecord(_ context.Context, query types.SHIPQuery) ([]types.UTXOReference, error) {
	matched, err := s.scanSHIP(func(rec *types.SHIPRecord) bool {
		if query.Domain != nil && rec.Domain != *query.Domain {
			return false
		}
		if len(query.Topics) > 0 && !contains(query.Topics, rec.Topic) {
			return false
		}
		if query.IdentityKey != nil && rec.IdentityKey != *query.IdentityKey {
			return false
		}
		return true
	})
	if err != nil {
		return nil, err
	}
	return paginate(matched, query.Limit, query.Skip, query.SortOrder), nil
}

// FindAll returns every SHIP record's outpoint, honoring limit/skip/sortOrder.
func (s *SHIPStorage) FindAll(_ context.Context, limit, skip *int, sortOrder *types.SortOrder) ([]types.UTXOReference, error) {
	all, err := s.scanSHIP(func(*types.SHIPRecord) bool { return true })
	if err != nil {
		return nil, err
	}
	return paginate(all, limit, skip, sortOrder), nil
}

// HostsForTopic returns the node's SHIP hosts for topic in oldest-first order.
func (s *SHIPStorage) HostsForTopic(_ context.Context, topic string) ([]SHIPHost, error) {
	records, err := s.scanSHIP(func(r *types.SHIPRecord) bool { return r.Topic == topic })
	if err != nil {
		return nil, err
	}
	slices.SortStableFunc(records, func(a, b *types.SHIPRecord) int { return a.CreatedAt.Compare(b.CreatedAt) })
	hosts := make([]SHIPHost, 0, len(records))
	for _, r := range records {
		hosts = append(hosts, SHIPHost{IdentityKey: r.IdentityKey, Domain: r.Domain})
	}
	return hosts, nil
}

// EnsureIndexes is a no-op on LevelDB — prefix iteration handles
// filtering for the volumes we expect (low hundreds of advertisements
// per node). The canonical contract requires the method to exist; we
// satisfy it without doing index work.
func (s *SHIPStorage) EnsureIndexes(_ context.Context) error { return nil }

// lookupRecord fetches a single SHIPRecord by outpoint. Returns
// (nil, nil) for not-found. Used by the federation advertiser's
// BEEF-empty fallback path: when an output's BEEF isn't in anvilstorage
// (a typical migrated state), we still need TopicOrService +
// IdentityKey + Domain to satisfy engine.SyncAdvertisements'
// "already advertised" filter — those fields live in our local SHIP
// record even when on-chain BEEF is absent.
func (s *SHIPStorage) lookupRecord(_ context.Context, txid string, outputIndex int) (*types.SHIPRecord, error) {
	body, err := s.db.Get(shipKey(txid, outputIndex), nil)
	if err != nil {
		if errors.Is(err, leveldb.ErrNotFound) {
			return nil, nil
		}
		return nil, fmt.Errorf("federation: lookup SHIP record: %w", err)
	}
	var rec types.SHIPRecord
	if err := json.Unmarshal(body, &rec); err != nil {
		return nil, fmt.Errorf("federation: decode SHIP record: %w", err)
	}
	return &rec, nil
}

// scanSHIP iterates every SHIP record in LevelDB key order and applies the predicate.
func (s *SHIPStorage) scanSHIP(pred func(*types.SHIPRecord) bool) ([]*types.SHIPRecord, error) {
	var matched []*types.SHIPRecord
	err := s.walkSHIP(func(rec *types.SHIPRecord) bool {
		if pred(rec) {
			matched = append(matched, rec)
		}
		return true
	})
	if err != nil {
		return nil, errors.Join(errDiscoveryQueryStorage, err)
	}
	return matched, nil
}

func (s *SHIPStorage) walkSHIP(visit func(*types.SHIPRecord) bool) error {
	iter := s.db.NewIterator(util.BytesPrefix([]byte(shipRecordPrefix)), nil)
	defer iter.Release()
	for iter.Next() {
		var rec types.SHIPRecord
		if err := json.Unmarshal(iter.Value(), &rec); err != nil {
			continue
		}
		if !visit(&rec) {
			break
		}
	}
	if err := iter.Error(); err != nil {
		return fmt.Errorf("federation: iterate SHIP records: %w", err)
	}
	return nil
}
