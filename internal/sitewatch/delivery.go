package sitewatch

import (
	"strings"
	"time"

	"github.com/BSVanon/Anvil/internal/doctor"
	"github.com/BSVanon/Anvil/internal/fsutil"
	"github.com/BSVanon/Anvil/internal/opsalert"
)

type receipt struct {
	Status doctor.Status `json:"status"`
	Epoch  uint64        `json:"epoch"`
	At     int64         `json:"at"`
}

var (
	_ opsalert.DeliveryStore         = (*Store)(nil)
	_ opsalert.DeliveryReceiptLister = (*Store)(nil)
)

func splitSubject(key string) (string, string, bool) { return strings.Cut(key, "#") }

func subjectKey(id, key string) string {
	if id == "" || key == "" || strings.Contains(id, "#") || strings.Contains(key, "#") {
		return ""
	}
	return id + "#" + key
}

func versionSubject(name string) string { return subjectKey(VersionID, doctor.AlertKey("site", name)) }

func validStatus(status doctor.Status) bool {
	return status == doctor.StatusOK || status == doctor.StatusWarn || status == doctor.StatusFail
}

func (s *Store) Delivered(id, key string) (doctor.Status, uint64, bool) {
	rec, ok := s.view.Load().receipts[subjectKey(id, key)]
	return rec.Status, rec.Epoch, ok
}

func (s *Store) DeliveryReceipts(id string) []opsalert.DeliveryReceipt {
	var receipts []opsalert.DeliveryReceipt
	for subject, rec := range s.view.Load().receipts {
		row, key, _ := splitSubject(subject)
		if id == "" || row == id {
			receipts = append(receipts, opsalert.DeliveryReceipt{ID: row, Key: key, Status: rec.Status, Epoch: rec.Epoch})
		}
	}
	return receipts
}

func (s *Store) MarkDelivered(id, key string, status doctor.Status, epoch uint64) error {
	if err := s.recordDelivery(id, key, status, epoch); err != nil {
		return err
	}
	if !s.writeMu.TryLock() {
		// An in-flight write can finish independently. The next write
		// retries the receipt if it was recorded after that write began.
		return ErrWatchState
	}
	defer s.writeMu.Unlock()
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.retryLocked()
}

func (s *Store) recordDelivery(id, key string, status doctor.Status, epoch uint64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	subject := subjectKey(id, key)
	owner, configured := s.owners[subject]
	if !configured || !validStatus(status) {
		return ErrDeliverySubject
	}
	if _, exists := s.file.Delivered[subject]; !exists && max(len(s.file.Delivered), s.receiptFloor) >= maxReceipts {
		return ErrCapacity
	}
	s.file.Delivered[subject] = receipt{Status: status, Epoch: epoch, At: s.now().Unix()}
	s.pendingDelivery[owner] = true
	s.dirty = true
	s.publish()
	return nil
}

// Retry is the first operation of each watch pass. MarkDelivered also retries
// immediately, writing the current version and receipt in the same file. A
// failed retry leaves the snapshot live and the pass can continue observing.
func (s *Store) Retry() error {
	if !s.writeMu.TryLock() {
		return ErrWatchState
	}
	defer s.writeMu.Unlock()
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.retryLocked()
}

func (s *Store) retryLocked() error {
	if !s.dirty {
		return nil
	}
	result := s.persist()
	s.publish()
	if s.unsure || result == fsutil.NotWritten {
		return ErrWatchState
	}
	return nil
}

func elapsed(now, since int64, hold time.Duration) bool {
	return now >= since && time.Unix(now, 0).Sub(time.Unix(since, 0)) >= hold
}

func (s *Store) holdFrom(name string, state siteState) (int64, bool) {
	if !s.alerting {
		return state.NewSince, true
	}
	rec, ok := s.file.Delivered[versionSubject(name)]
	return rec.At, ok && rec.Epoch >= state.Epoch
}

func (s *Store) expire(name string, next *siteState, now int64) {
	if next.Acked == "" || len(next.Unacked) == 0 || next.Expired {
		return
	}
	from, delivered := s.holdFrom(name, *next)
	next.Expired = delivered && elapsed(now, from, s.hold)
}
