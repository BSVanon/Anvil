package publication

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"

	"github.com/BSVanon/Anvil/internal/strictjson"
)

const (
	FileName       = "publication-delivery.json"
	MaxEntries     = 256
	RetryInterval  = 10 * time.Minute
	WarningAge     = time.Hour
	Expiry         = 7 * 24 * time.Hour
	MaxLegacyBytes = 64 << 20
)

// Entry tracks one advertisement transaction's delivery for one protocol.
// LocalSubmitted is checkpointed as well so a crash between recording and
// local admission resumes safely without minting a replacement transaction.
type Entry struct {
	TxID              string    `json:"txid"`
	Protocol          string    `json:"protocol"`
	Beef              []byte    `json:"beef"`
	RemainingTrackers []string  `json:"remaining_trackers"`
	FirstSeen         time.Time `json:"first_seen"`
	LocalSubmitted    bool      `json:"local_submitted"`
}

type diskState struct {
	Version int     `json:"version"`
	Entries []Entry `json:"entries"`
}

// ReadLegacyDelivery reads the v3.10.1 envelope without rewriting it.
func ReadLegacyDelivery(dataDir string) ([]Entry, error) {
	f, err := os.Open(filepath.Join(dataDir, FileName))
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("open publication delivery ledger: %w", err)
	}
	defer f.Close()
	limited := io.LimitReader(f, MaxLegacyBytes+1)
	body, err := io.ReadAll(limited)
	if err != nil {
		return nil, fmt.Errorf("read publication delivery ledger: %w", err)
	}
	if len(body) > MaxLegacyBytes {
		return nil, fmt.Errorf("publication delivery ledger exceeds %d bytes", MaxLegacyBytes)
	}
	var state diskState
	if err := strictjson.Decode(body, &state, true); err != nil {
		return nil, fmt.Errorf("decode publication delivery ledger: %w", err)
	}
	if state.Version != 1 {
		return nil, fmt.Errorf("publication delivery ledger has unsupported version %d", state.Version)
	}
	if len(state.Entries) > MaxEntries {
		return nil, errors.New("publication delivery ledger exceeded its entry limit")
	}
	return state.Entries, nil
}
