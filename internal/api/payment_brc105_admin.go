package api

import (
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

// The operator's view of the BRC-105 recovery records (payment_brc105_recovery.go):
// list what is waiting and delete a record that will never be inserted. The
// routes sit behind the admin mux's operator guard. A listing carries the
// record's id, its transaction id, the output index, whether a running request
// owns it and whether it can be read; never the BEEF, the sealed signing tuple
// or any payer detail.

var brc105RecoveryIDPattern = regexp.MustCompile(`^[0-9a-f]{64}-[0-9a-f]{16}$`)

type brc105RecoveryEntry struct {
	ID          string `json:"id"`
	TxID        string `json:"txid"`
	OutputIndex uint32 `json:"outputIndex"`
	Live        bool   `json:"live"`
	Readable    bool   `json:"readable"`
}

type brc105RecoveryList struct {
	Records []brc105RecoveryEntry `json:"records"`
	Total   int                   `json:"total"`
}

// listEntries reports every pending record in name order, at most the store's
// capacity of them.
func (s *brc105RecoveryStore) listEntries() ([]brc105RecoveryEntry, error) {
	names, err := s.pending()
	if err != nil {
		return nil, err
	}
	entries := make([]brc105RecoveryEntry, 0, len(names))
	for _, name := range names {
		if len(entries) >= brc105RecoveryCapacity {
			break
		}
		id := strings.TrimSuffix(name, ".json")
		entry := brc105RecoveryEntry{ID: id}
		if rec, err := s.read(name); err == nil {
			entry.TxID, entry.OutputIndex, entry.Readable = rec.TxID, rec.OutputIndex, true
		} else if cut := strings.IndexByte(id, '-'); cut > 0 {
			entry.TxID = id[:cut]
		}
		s.mu.Lock()
		_, entry.Live = s.live[name]
		s.mu.Unlock()
		entries = append(entries, entry)
	}
	return entries, nil
}

type brc105DeleteOutcome int

const (
	brc105Deleted brc105DeleteOutcome = iota
	brc105DeleteMissing
	brc105DeleteLive
	brc105DeleteFailed
)

// deleteRecord removes one record by id. A record a running request owns is
// refused, and the delete waits for a retry pass in progress so it never
// removes a record under one.
func (s *brc105RecoveryStore) deleteRecord(id string) brc105DeleteOutcome {
	name := id + ".json"
	s.passMu.Lock()
	defer s.passMu.Unlock()
	s.mu.Lock()
	_, owned := s.live[name]
	closed := s.closed
	s.mu.Unlock()
	if owned {
		return brc105DeleteLive
	}
	if closed {
		return brc105DeleteFailed
	}
	if _, err := os.Stat(filepath.Join(s.dir, name)); err != nil {
		if os.IsNotExist(err) {
			return brc105DeleteMissing
		}
		return brc105DeleteFailed
	}
	s.remove(name)
	if _, err := os.Stat(filepath.Join(s.dir, name)); err == nil {
		return brc105DeleteFailed
	}
	return brc105Deleted
}

func (s *Server) adminBRC105Recovery(w http.ResponseWriter) *brc105RecoveryStore {
	if s.paymentGate != nil && s.paymentGate.brc105 != nil && s.paymentGate.brc105.recovery != nil {
		return s.paymentGate.brc105.recovery
	}
	writeCodedError(w, http.StatusNotFound, "ERR_BRC105_DISABLED", "The node takes no BRC-105 payment.")
	return nil
}

func (s *Server) handleAdminBRC105Recovery(w http.ResponseWriter, r *http.Request) {
	store := s.adminBRC105Recovery(w)
	if store == nil {
		return
	}
	entries, err := store.listEntries()
	if err != nil {
		writeCodedError(w, http.StatusInternalServerError, "ERR_BRC105_RECOVERY_LIST", "The recovery records could not be listed.")
		return
	}
	writeJSON(w, http.StatusOK, brc105RecoveryList{Records: entries, Total: len(entries)})
}

func (s *Server) handleAdminBRC105RecoveryDelete(w http.ResponseWriter, r *http.Request) {
	store := s.adminBRC105Recovery(w)
	if store == nil {
		return
	}
	id := r.PathValue("id")
	if !brc105RecoveryIDPattern.MatchString(id) {
		writeCodedError(w, http.StatusBadRequest, "ERR_BRC105_RECOVERY_ID", "The record id is malformed.")
		return
	}
	switch store.deleteRecord(id) {
	case brc105Deleted:
		writeJSON(w, http.StatusOK, map[string]interface{}{"id": id, "deleted": true})
	case brc105DeleteMissing:
		writeCodedError(w, http.StatusNotFound, "ERR_BRC105_RECOVERY_UNKNOWN", "No such recovery record.")
	case brc105DeleteLive:
		writeCodedError(w, http.StatusConflict, "ERR_BRC105_RECOVERY_LIVE", "A running payment owns this record; try again after it finishes.")
	default:
		writeCodedError(w, http.StatusInternalServerError, "ERR_BRC105_RECOVERY_DELETE", "The record could not be deleted.")
	}
}
