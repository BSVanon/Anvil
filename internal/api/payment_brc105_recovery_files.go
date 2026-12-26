package api

import (
	"os"
	"sort"
	"strings"

	"github.com/BSVanon/Anvil/internal/storage"
)

func recoveryTxID(name string) string {
	txid, _, _ := strings.Cut(name, "-")
	return txid
}

// removed updates the index with the recovery store lock held.
func (s *brc105RecoveryStore) removed(name string) {
	delete(s.live, name)
	s.count--
	txid := recoveryTxID(name)
	s.kept[txid]--
	if s.kept[txid] <= 0 {
		delete(s.kept, txid)
	}
}

func (s *brc105RecoveryStore) keeps(txid string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.kept[txid] > 0
}

func (s *brc105RecoveryStore) pending() ([]string, error) {
	entries, err := os.ReadDir(s.dir)
	if err != nil {
		return nil, err
	}
	var names []string
	for _, entry := range entries {
		if strings.HasSuffix(entry.Name(), ".json") {
			names = append(names, entry.Name())
		}
	}
	sort.Strings(names)
	return names, nil
}

// recordsOf lists the pending records of txid (save names them txid-nonce).
func (s *brc105RecoveryStore) recordsOf(txid string) []string {
	names, err := s.pending()
	if err != nil {
		return nil
	}
	var of []string
	for _, name := range names {
		if strings.HasPrefix(name, txid+"-") {
			of = append(of, name)
		}
	}
	return of
}

// hasLargeRecordBinding reports a versioned record: storage's, or a multipart
// payment's on another opted-in route. Those records may hold a payment up to
// the multipart limit, so they get the larger read and write bound.
func (rec brc105RecoveryRecord) hasLargeRecordBinding() bool {
	return rec.hasStorageBinding() || strings.HasPrefix(rec.Request, brc105MultipartRecoveryVersion)
}

// canRecord is the offer-time check for a multipart-capable route outside
// storage: a free slot, a directory the node can read, write and search, and
// free disk space for one header payment's record. A store that fails it can
// record no payment, a header payment's included, so no offer is made (as for
// a full store). A statfs error counts as no room. Settlement takes the slot.
// It returns the free space it read: one offer judges hasLargeRoom from that
// same reading, never from a second one.
func (s *brc105RecoveryStore) canRecord() (free int64, ok bool) {
	if !s.ready() || storage.CheckWritableDirectory(s.dir) != nil {
		return 0, false
	}
	diskFree := s.diskFree
	if diskFree == nil {
		diskFree = storage.DiskFree
	}
	free, err := diskFree(s.dir)
	if err != nil {
		return 0, false
	}
	return free, free > brc105RecoveryMaxBytes
}

// hasLargeRoom is whether free, canRecord's reading, leaves room for one
// record of the largest size.
func hasLargeRoom(free int64) bool {
	return free > brc105StorageRecoveryMaxBytes
}
