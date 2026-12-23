package api

import (
	"encoding/json"
	"os"
	"path/filepath"
	"time"
)

const selfRestartRecordFile = "self_restart.json"

type selfRestartRecord struct {
	At string `json:"at"` // RFC 3339, UTC
}

// lastSelfRestart is the later of this process's own record and the one in the
// data directory, so "at most once per day" survives the restart it caused.
// An unreadable record counts as none: the one-hour quiet rule still holds.
func (a *adminState) lastSelfRestart() time.Time {
	st := &a.selfRestart
	st.mu.Lock()
	last := st.lastRestart
	st.mu.Unlock()
	if a.cfg.DataDir == "" {
		return last
	}
	data, err := os.ReadFile(filepath.Join(a.cfg.DataDir, selfRestartRecordFile))
	if err != nil || len(data) > 1024 {
		return last
	}
	var record selfRestartRecord
	if json.Unmarshal(data, &record) != nil {
		return last
	}
	at, err := time.Parse(time.RFC3339, record.At)
	if err != nil || at.After(a.now().Add(selfRestartQuiet)) {
		return last // a time far in the future is not a record of ours
	}
	if at.After(last) {
		return at
	}
	return last
}

// recordSelfRestart notes the restart in memory and, when there is a data
// directory, in a small file written atomically. It reports false when the
// file cannot be written; the caller then does not restart.
func (a *adminState) recordSelfRestart(now time.Time) bool {
	if a.cfg.DataDir != "" && !a.writeSelfRestartRecord(now) {
		return false
	}
	st := &a.selfRestart
	st.mu.Lock()
	st.lastRestart = now
	st.mu.Unlock()
	return true
}

func (a *adminState) writeSelfRestartRecord(now time.Time) bool {
	data, err := json.Marshal(selfRestartRecord{At: now.UTC().Format(time.RFC3339)})
	if err != nil {
		return false
	}
	path := filepath.Join(a.cfg.DataDir, selfRestartRecordFile)
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return false
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return false
	}
	return true
}
