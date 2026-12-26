package storage

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/syndtr/goleveldb/leveldb"
	"github.com/syndtr/goleveldb/leveldb/opt"
)

var ErrTakedown = errors.New("the object is being taken down")

const (
	TakedownAfterMarker = "after marker"
	// TakedownBeforeReferenceKept is the window the kept reference cannot
	// cover: the wallet committed the action, the reference is not written.
	TakedownBeforeReferenceKept = "before reference kept"
	TakedownAfterCreateAction   = "after CreateAction"
	TakedownAfterSignAction     = "after SignAction"
	TakedownAfterBEEFWrite      = "after BEEF write"
	TakedownAfterSubmit         = "after submit"
	TakedownAfterUnlink         = "after unlink"
)

// TakedownRevocation is the crash-safe state for one advert output. BEEF is
// written before Submitted can become true, and submission precedes Sent.
type TakedownRevocation struct {
	Outpoint  string `json:"outpoint"`
	BEEF      []byte `json:"beef"`
	Submitted bool   `json:"submitted,omitempty"`
	Sent      bool   `json:"sent,omitempty"`
}

// TakedownObject durably hides an object, revokes every matching wallet tip,
// then removes its bytes and accounting record. The retry worker resumes every
// marked transition after a crash.
func (s *Store) TakedownObject(ctx context.Context, advertiser *Advertiser, id string) error {
	if err := s.markTakedown(id); err != nil {
		return err
	}
	if err := s.failTakedown(TakedownAfterMarker); err != nil {
		return err
	}
	obj, err := s.beginTakedown(id)
	if errors.Is(err, ErrAdvertisementBusy) {
		return nil
	}
	if err != nil {
		return err
	}
	defer s.endAdvert(id)
	return s.finishTakedown(ctx, advertiser, obj)
}

func (s *Store) failTakedown(point string) error {
	if s.opts.TakedownFailpoint == nil {
		return nil
	}
	return s.opts.TakedownFailpoint(point)
}

func (s *Store) markTakedown(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	obj, ok, err := s.getObject(id)
	if err != nil || !ok {
		if err == nil {
			err = os.ErrNotExist
		}
		return err
	}
	if obj.Takedown {
		return nil
	}
	obj.Takedown = true
	return s.writeObject(obj)
}

// MarkTakedownsByHash atomically marks every local record for hash. A PUT
// cannot commit the same hash after BlockHash because commit checks the
// blocklist while holding this same mutex.
func (s *Store) MarkTakedownsByHash(hash string) ([]Object, error) {
	hash, err := normalizeHash(hash)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	iter := s.db.NewIterator(nil, nil)
	prefix := string(hashPrefix(hash))
	var objects []Object
	for ok := iter.Seek([]byte(prefix)); ok && strings.HasPrefix(string(iter.Key()), prefix); ok = iter.Next() {
		id := strings.TrimPrefix(string(iter.Key()), prefix)
		obj, found, getErr := s.getObject(id)
		if getErr != nil {
			iter.Release()
			return nil, getErr
		}
		if found {
			obj.Takedown = true
			objects = append(objects, obj)
		}
	}
	iterErr := iter.Error()
	iter.Release()
	if iterErr != nil {
		return nil, iterErr
	}
	batch := new(leveldb.Batch)
	for _, obj := range objects {
		raw, err := json.Marshal(obj)
		if err != nil {
			return nil, err
		}
		batch.Put(objectKey(obj.ID), raw)
	}
	if err := s.db.Write(batch, &opt.WriteOptions{Sync: true}); err != nil {
		return nil, err
	}
	return objects, nil
}

func (s *Store) beginTakedown(id string) (Object, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.advertising[id] {
		return Object{}, ErrAdvertisementBusy
	}
	obj, ok, err := s.getObject(id)
	if err != nil || !ok {
		if err == nil {
			err = os.ErrNotExist
		}
		return Object{}, err
	}
	if !obj.Takedown {
		return Object{}, errors.New("storage takedown marker is missing")
	}
	s.advertising[id] = true
	return obj, nil
}

func (s *Store) finishTakedown(ctx context.Context, advertiser *Advertiser, obj Object) error {
	current, err := s.recoverRevocationActions(ctx, advertiser, obj.ID)
	if err != nil {
		return err
	}
	held := revocationOutpoints(current.TakedownRevocations)
	for _, revocation := range current.TakedownRevocations {
		if err := s.completeTakedownRevocation(ctx, advertiser, current.ID, revocation); err != nil {
			return err
		}
	}

	outputs, err := advertiser.matchingWalletAdvertisements(ctx, current, false)
	if err != nil {
		return err
	}
	for _, output := range outputs {
		if _, ok := held[output.Outpoint]; ok {
			continue
		}
		if err := s.checkTakedownOpenRoom(current.ID, output.Outpoint); err != nil {
			return err
		}
		// A wallet-only renewal must reach tm_uhrp before its revocation;
		// otherwise the overlay cannot connect the pure RV to the old tip.
		// Duplicate submission of an already admitted advert is idempotent.
		if err := advertiser.Submit(ctx, output.Advertisement); err != nil {
			return err
		}
		keep := func(reference string) error {
			return s.keepTakedownOpenAction(current.ID, output.Outpoint, reference)
		}
		revocation, err := advertiser.BuildRevocation(ctx, current, output.Advertisement, keep, s.failTakedown)
		if err != nil {
			return err
		}
		if err := s.recordTakedownRevocation(current.ID, revocation); err != nil {
			return err
		}
		if err := s.failTakedown(TakedownAfterBEEFWrite); err != nil {
			return err
		}
		held[output.Outpoint] = struct{}{}
		if err := s.completeTakedownRevocation(ctx, advertiser, current.ID, revocation); err != nil {
			return err
		}
	}

	current, err = s.recoverRevocationActions(ctx, advertiser, current.ID)
	if err != nil {
		return err
	}
	for _, revocation := range current.TakedownRevocations {
		if !revocation.Submitted || !revocation.Sent {
			return errors.New("UHRP revocation is not fully submitted")
		}
	}
	remaining, err := advertiser.matchingWalletAdvertisements(ctx, current, false)
	if err != nil {
		return err
	}
	if len(remaining) != 0 {
		return errors.New("spendable UHRP advertisement remains after takedown")
	}
	for _, outpoint := range []string{current.AdvertOutpoint, current.PendingAdvertOutpoint} {
		if outpoint != "" && !submittedRevocationCovers(current.TakedownRevocations, outpoint) {
			return fmt.Errorf("UHRP advertisement %s has no submitted spending transaction", outpoint)
		}
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	current, ok, err := s.getObject(current.ID)
	if err != nil || !ok {
		if err == nil {
			err = os.ErrNotExist
		}
		return err
	}
	return s.deleteLocked(current)
}

func (s *Store) completeTakedownRevocation(ctx context.Context, advertiser *Advertiser, id string, revocation TakedownRevocation) error {
	if !revocation.Submitted {
		if err := advertiser.SubmitRevocation(ctx, revocation.BEEF); err != nil {
			return err
		}
		if err := s.failTakedown(TakedownAfterSubmit); err != nil {
			return err
		}
		revocation.Submitted = true
		if err := s.updateTakedownRevocation(id, revocation); err != nil {
			return err
		}
	}
	if !revocation.Sent {
		if err := advertiser.SendRevocation(ctx, revocation); err != nil {
			return err
		}
		revocation.Sent = true
		if err := s.updateTakedownRevocation(id, revocation); err != nil {
			return err
		}
	}
	return nil
}

func (s *Store) takedownObject(id string) (Object, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	obj, ok, err := s.getObject(id)
	if err == nil && !ok {
		err = os.ErrNotExist
	}
	return obj, err
}

func (s *Store) recordTakedownRevocation(id string, revocation TakedownRevocation) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	obj, ok, err := s.getObject(id)
	if err != nil || !ok {
		if err == nil {
			err = os.ErrNotExist
		}
		return err
	}
	for _, existing := range obj.TakedownRevocations {
		if existing.Outpoint == revocation.Outpoint {
			return nil
		}
	}
	obj.TakedownRevocations = append(obj.TakedownRevocations, revocation)
	obj.TakedownOpenActions = withoutOpenAction(obj.TakedownOpenActions, revocation.Outpoint)
	return s.writeObject(obj)
}

func (s *Store) updateTakedownRevocation(id string, revocation TakedownRevocation) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	obj, ok, err := s.getObject(id)
	if err != nil || !ok {
		if err == nil {
			err = os.ErrNotExist
		}
		return err
	}
	for i := range obj.TakedownRevocations {
		if obj.TakedownRevocations[i].Outpoint == revocation.Outpoint {
			obj.TakedownRevocations[i] = revocation
			return s.writeObject(obj)
		}
	}
	return errors.New("stored UHRP revocation is missing")
}

func revocationOutpoints(revocations []TakedownRevocation) map[string]struct{} {
	outpoints := make(map[string]struct{}, len(revocations))
	for _, revocation := range revocations {
		outpoints[revocation.Outpoint] = struct{}{}
	}
	return outpoints
}

func submittedRevocationCovers(revocations []TakedownRevocation, outpoint string) bool {
	for _, revocation := range revocations {
		if revocation.Submitted && (revocation.Outpoint == outpoint || beefSpendsOutpoint(revocation.BEEF, outpoint)) {
			return true
		}
	}
	return false
}

func beefSpendsOutpoint(raw []byte, encoded string) bool {
	outpoint, err := transaction.OutpointFromString(encoded)
	if err != nil {
		return false
	}
	_, tx, _, err := transaction.ParseBeef(raw)
	if err != nil || tx == nil {
		return false
	}
	return transactionSpendsOutpoint(tx, *outpoint, make(map[string]struct{}))
}

func transactionSpendsOutpoint(tx *transaction.Transaction, outpoint transaction.Outpoint, seen map[string]struct{}) bool {
	if tx == nil {
		return false
	}
	txid := tx.TxID().String()
	if _, ok := seen[txid]; ok {
		return false
	}
	seen[txid] = struct{}{}
	for _, input := range tx.Inputs {
		if input.SourceTXID != nil && input.SourceTXID.IsEqual(&outpoint.Txid) && input.SourceTxOutIndex == outpoint.Index {
			return true
		}
		if transactionSpendsOutpoint(input.SourceTransaction, outpoint, seen) {
			return true
		}
	}
	return false
}

func containsString(values []string, want string) bool {
	for _, value := range values {
		if value == want {
			return true
		}
	}
	return false
}
