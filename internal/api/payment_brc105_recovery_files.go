package api

import (
	"os"
	"sort"
	"strings"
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
