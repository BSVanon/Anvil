package federation

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/BSVanon/Anvil/internal/overlay/overlayctx"
	"github.com/BSVanon/Anvil/internal/overlay/storage"
	"github.com/bsv-blockchain/go-overlay-discovery-services/pkg/types"
	"github.com/syndtr/goleveldb/leveldb"
	"github.com/syndtr/goleveldb/leveldb/util"
)

// SLAPStorage implements slap.StorageInterface, mirroring SHIPStorage
// but for the SLAP record schema (Service instead of Topic field). See
// the canonical slap.StorageInterface in go-overlay-discovery-services
// for the exact contract.
type SLAPStorage struct {
	db *leveldb.DB
}

// NewSLAPStorage constructs a LevelDB-backed SLAP storage adapter.
func NewSLAPStorage(db *leveldb.DB) *SLAPStorage {
	return &SLAPStorage{db: db}
}

func slapKey(txid string, outputIndex int) []byte {
	return []byte(fmt.Sprintf("%s%s:%d", slapRecordPrefix, txid, outputIndex))
}

// StoreSLAPRecord persists a SLAP record.
func (s *SLAPStorage) StoreSLAPRecord(ctx context.Context, txid string, outputIndex int, identityKey, domain, service string) error {
	discoveryRecordsMu.Lock()
	defer discoveryRecordsMu.Unlock()
	if allowed, err := overlayctx.CheckReplayAdmission(ctx); err != nil || !allowed {
		return err
	}
	key := slapKey(txid, outputIndex)
	exists, err := storage.ReadResult(s.db.Has(key, nil))
	if err != nil {
		return fmt.Errorf("federation: check SLAP record: %w", err)
	}
	if exists {
		return nil
	}
	rec := types.SLAPRecord{
		Txid:        txid,
		OutputIndex: outputIndex,
		IdentityKey: identityKey,
		Domain:      domain,
		Service:     service,
		CreatedAt:   clock(),
	}
	body, err := json.Marshal(rec)
	if err != nil {
		return fmt.Errorf("federation: marshal SLAP record: %w", err)
	}
	if err := s.db.Put(key, body, nil); err != nil {
		return fmt.Errorf("federation: store SLAP record: %w", err)
	}
	return nil
}

// DeleteSLAPRecord removes a SLAP record on UTXO spend.
func (s *SLAPStorage) DeleteSLAPRecord(_ context.Context, txid string, outputIndex int) error {
	discoveryRecordsMu.Lock()
	defer discoveryRecordsMu.Unlock()
	key := slapKey(txid, outputIndex)
	if exists, err := storage.ReadResult(s.db.Has(key, nil)); err != nil || !exists {
		return err
	}
	if err := s.db.Delete(key, nil); err != nil {
		return fmt.Errorf("federation: delete SLAP record: %w", err)
	}
	return nil
}

// FindRecord returns UTXOReferences matching the SLAP query filters.
func (s *SLAPStorage) FindRecord(_ context.Context, query types.SLAPQuery) ([]types.UTXOReference, error) {
	matched, err := s.scanSLAP(func(rec *types.SLAPRecord) bool {
		if query.Domain != nil && rec.Domain != *query.Domain {
			return false
		}
		if query.Service != nil && rec.Service != *query.Service {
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
	return paginateSLAP(matched, query.Limit, query.Skip, query.SortOrder), nil
}

// FindAll returns every SLAP record's outpoint.
func (s *SLAPStorage) FindAll(_ context.Context, limit, skip *int, sortOrder *types.SortOrder) ([]types.UTXOReference, error) {
	all, err := s.scanSLAP(func(*types.SLAPRecord) bool { return true })
	if err != nil {
		return nil, err
	}
	return paginateSLAP(all, limit, skip, sortOrder), nil
}

// EnsureIndexes is a no-op on LevelDB.
func (s *SLAPStorage) EnsureIndexes(_ context.Context) error { return nil }

// lookupRecord mirrors SHIPStorage.lookupRecord for SLAP records.
// Used by the federation advertiser's BEEF-empty fallback path.
func (s *SLAPStorage) lookupRecord(_ context.Context, txid string, outputIndex int) (*types.SLAPRecord, error) {
	body, err := s.db.Get(slapKey(txid, outputIndex), nil)
	if err != nil {
		if errors.Is(err, leveldb.ErrNotFound) {
			return nil, nil
		}
		return nil, fmt.Errorf("federation: lookup SLAP record: %w", err)
	}
	var rec types.SLAPRecord
	if err := json.Unmarshal(body, &rec); err != nil {
		return nil, fmt.Errorf("federation: decode SLAP record: %w", err)
	}
	return &rec, nil
}

func (s *SLAPStorage) scanSLAP(pred func(*types.SLAPRecord) bool) ([]*types.SLAPRecord, error) {
	var matched []*types.SLAPRecord
	err := s.walkSLAP(func(rec *types.SLAPRecord) bool {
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

func (s *SLAPStorage) walkSLAP(visit func(*types.SLAPRecord) bool) error {
	iter := s.db.NewIterator(util.BytesPrefix([]byte(slapRecordPrefix)), nil)
	defer iter.Release()
	for iter.Next() {
		var rec types.SLAPRecord
		if err := json.Unmarshal(iter.Value(), &rec); err != nil {
			continue
		}
		if !visit(&rec) {
			break
		}
	}
	if err := iter.Error(); err != nil {
		return fmt.Errorf("federation: iterate SLAP records: %w", err)
	}
	return nil
}
