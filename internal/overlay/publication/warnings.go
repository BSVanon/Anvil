package publication

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"
)

// PendingOlderThan reads the ledger without changing it and counts unexpired
// entries older than age. It is used by config loading so doctor can warn.
func PendingOlderThan(dataDir string, age time.Duration, now time.Time) (int, error) {
	f, err := os.Open(filepath.Join(dataDir, FileName))
	if errors.Is(err, os.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("open publication delivery ledger: %w", err)
	}
	defer f.Close()
	var state diskState
	decoder := json.NewDecoder(io.LimitReader(f, maxLedgerBytes+1))
	if err := decoder.Decode(&state); err != nil {
		return 0, fmt.Errorf("decode publication delivery ledger: %w", err)
	}
	if state.Version != 1 {
		return 0, fmt.Errorf("publication delivery ledger has unsupported version %d", state.Version)
	}
	warningCutoff := now.UTC().Add(-age)
	expiryCutoff := now.UTC().Add(-Expiry)
	count := 0
	for _, entry := range state.Entries {
		if entry.FirstSeen.After(expiryCutoff) && !entry.FirstSeen.After(warningCutoff) {
			count++
		}
	}
	return count, nil
}
