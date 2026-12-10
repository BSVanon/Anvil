package migrationrun

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"syscall"

	"github.com/BSVanon/Anvil/internal/overlay/declared"
	"github.com/BSVanon/Anvil/internal/overlay/v3engine"
	"github.com/BSVanon/Anvil/internal/sitesfile"
	"github.com/syndtr/goleveldb/leveldb"
	"github.com/syndtr/goleveldb/leveldb/util"
)

type markerState struct {
	Status       string             `json:"status"`
	LegacyDigest string             `json:"legacy_digest"`
	Refused      []declared.Refused `json:"refused,omitempty"`
	Pending      []string           `json:"pending,omitempty"`
}

type legacyDigestStats struct {
	Digest  string
	Records int
	Bytes   int64
}

func readMarker(dataDir string) (markerState, bool, error) {
	path := MarkerPath(dataDir)
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return markerState{}, false, nil
	}
	if err != nil {
		return markerState{}, false, fmt.Errorf("inspect declared migration marker: %w", err)
	}
	if !info.Mode().IsRegular() {
		return markerState{}, false, errors.New("declared migration marker is not a regular file")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return markerState{}, false, fmt.Errorf("read declared migration marker: %w", err)
	}
	var state markerState
	if err := json.Unmarshal(data, &state); err != nil {
		if string(data) == "complete\n" {
			return markerState{Status: "complete"}, true, nil
		}
		return markerState{}, false, errors.New("declared migration marker is invalid")
	}
	if state.Status != "complete" && state.Status != "complete_with_refusals" {
		return markerState{}, false, errors.New("declared migration marker is invalid")
	}
	return state, true, nil
}

func writeMarker(dataDir string, state markerState) error {
	info, err := os.Stat(dataDir)
	if err != nil {
		return fmt.Errorf("stat data directory: %w", err)
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return errors.New("stat data directory owner")
	}
	data, err := json.Marshal(state)
	if err != nil {
		return errors.New("encode declared migration marker")
	}
	data = append(data, '\n')
	if err := sitesfile.AtomicWriteFile(MarkerPath(dataDir), data, fs.FileMode(0o600), int(stat.Uid), int(stat.Gid)); err != nil {
		return fmt.Errorf("write declared migration marker: %w", err)
	}
	return nil
}

// These are the three local-only v3.8 lookup key families. Numeric bytes keep
// retired product vocabulary out of the running code and public surfaces.
var legacyLookupPrefixes = [][]byte{
	{108, 107, 95, 100, 101, 120, 115, 119, 97, 112, 58, 105, 116, 101, 109, 58},
	{108, 107, 95, 111, 114, 100, 108, 111, 99, 107, 58, 105, 116, 101, 109, 58},
	{108, 107, 95, 111, 114, 100, 108, 111, 99, 107, 98, 117, 121, 58, 105, 116, 101, 109, 58},
}

func digestLegacyLookups(ctx context.Context, db *leveldb.DB) (legacyDigestStats, error) {
	hash := sha256.New()
	stats := legacyDigestStats{}
	var length [8]byte
	for i, prefix := range legacyLookupPrefixes {
		hash.Write([]byte{byte(i)})
		iter := db.NewIterator(util.BytesPrefix(prefix), nil)
		for iter.Next() {
			if err := ctx.Err(); err != nil {
				iter.Release()
				return legacyDigestStats{}, err
			}
			key, value := iter.Key(), iter.Value()
			binary.BigEndian.PutUint64(length[:], uint64(len(key)))
			hash.Write(length[:])
			hash.Write(key)
			binary.BigEndian.PutUint64(length[:], uint64(len(value)))
			hash.Write(length[:])
			hash.Write(value)
			stats.Records++
			stats.Bytes += int64(len(key) + len(value))
		}
		err := iter.Error()
		iter.Release()
		if err != nil {
			return legacyDigestStats{}, err
		}
	}
	stats.Digest = hex.EncodeToString(hash.Sum(nil))
	return stats, nil
}

func refreshDowngradeFence(ctx context.Context, db *leveldb.DB, items []embeddedDeclaration, state *markerState) (bool, error) {
	current, err := digestLegacyLookups(ctx, db)
	if err != nil {
		return false, err
	}
	changed := state.LegacyDigest != "" && state.LegacyDigest != current.Digest
	if state.LegacyDigest == "" && current.Records != 0 {
		changed = true
	}
	if changed {
		for _, item := range items {
			if err := v3engine.InvalidateDeclaredNamespaceCompletions(db, item.decl.Manager, ""); err != nil {
				return false, err
			}
		}
	}
	state.LegacyDigest = current.Digest
	return changed, nil
}

// ReadRefusals returns first-upgrade declaration conflicts retained by the
// migration marker so diagnostics can keep reporting them on later boots.
func ReadRefusals(dataDir string) []declared.Refused {
	state, found, err := readMarker(dataDir)
	if err != nil || !found {
		return nil
	}
	return append([]declared.Refused(nil), state.Refused...)
}
