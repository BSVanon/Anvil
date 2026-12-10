package storage

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"math"
	"os"
	"path/filepath"

	"github.com/BSVanon/Anvil/internal/config"
	"github.com/syndtr/goleveldb/leveldb/util"
)

// Status is the capacity read GET /admin/storage and `anvil storage status`
// answer. Byte counts are bytes; FreeDisk is null when the filesystem cannot
// be inspected.
type Status struct {
	Enabled             bool   `json:"enabled"`
	MaxBytes            int64  `json:"max_bytes"`
	Used                int64  `json:"used"`
	Reserved            int64  `json:"reserved"`
	FreeDisk            *int64 `json:"free_disk"`
	Floor               int64  `json:"floor"`
	MaxObject           int64  `json:"max_object"`
	MinRetentionMinutes int64  `json:"min_retention_minutes"`
	MaxRetentionMinutes int64  `json:"max_retention_minutes"`
	PricePerGBMonthSats int64  `json:"price_per_gb_month_sats"`
	FileCount           int    `json:"file_count"`
	PendingAdverts      int    `json:"pending_adverts"`
	Draining            bool   `json:"draining"`
	DrainingReason      string `json:"draining_reason"`
	LastExpiry          int64  `json:"last_expiry"`
}

// Status reads the store's capacity now.
func (s *Store) Status() Status {
	s.mu.Lock()
	s.expireLocked(s.opts.Now())
	status := statusFor(s.opts)
	status.Used, status.Reserved, status.FileCount = s.used, s.reserved, s.objects
	iter := s.db.NewIterator(util.BytesPrefix([]byte(prefixObject)), nil)
	for iter.Next() {
		var obj Object
		if json.Unmarshal(iter.Value(), &obj) == nil {
			if obj.PendingAdvertOutpoint != "" {
				status.PendingAdverts++
			}
			if !obj.Expired(s.opts.Now()) && obj.Expiry > status.LastExpiry {
				status.LastExpiry = obj.Expiry
			}
		}
	}
	iter.Release()
	s.mu.Unlock()
	return status
}

// FileCount returns the in-memory object-record count. Discovery uses this
// rather than scanning the store.
func (s *Store) FileCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.objects
}

// UnexpiredFileCount reports how many object records still represent a paid
// retention obligation. It deliberately includes takedown-marked records only
// while they are unexpired, so disabled boot can distinguish a live obligation
// from a crash-marked record whose term already ended.
func (s *Store) UnexpiredFileCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.opts.Now()
	count := 0
	iter := s.db.NewIterator(util.BytesPrefix([]byte(prefixObject)), nil)
	for iter.Next() {
		var obj Object
		if json.Unmarshal(iter.Value(), &obj) == nil && !obj.Expired(now) {
			count++
		}
	}
	iter.Release()
	return count
}

// StatusWithoutStore is the capacity read for a node whose store is not
// open (storage disabled): the settings and the free disk, nothing stored.
func StatusWithoutStore(opts Options) Status {
	status := statusFor(opts)
	status.Enabled = false
	return status
}

func statusFor(opts Options) Status {
	status := Status{
		Enabled: opts.Enabled, MaxBytes: opts.MaxBytes, Floor: opts.MinFreeBytes, MaxObject: opts.MaxObjectBytes,
		MinRetentionMinutes: opts.MinRetentionMinutes, MaxRetentionMinutes: opts.MaxRetentionMinutes,
		PricePerGBMonthSats: opts.PricePerGBMonthSats,
	}
	if free, err := opts.FreeDisk(); err == nil {
		status.FreeDisk = &free
	}
	return status
}

// CapExceedsDisk reports that the cap is more than the disk can hold: more
// than the free space plus what storage already uses.
func (st Status) CapExceedsDisk() bool {
	return st.Enabled && st.FreeDisk != nil && st.MaxBytes > addBytes(*st.FreeDisk, st.Used)
}

// FloorReached reports that free space, less what open reservations will
// still write, is at or under the floor, so every upload is refused.
func (st Status) FloorReached() bool {
	return st.Enabled && st.FreeDisk != nil && *st.FreeDisk-st.Reserved <= st.Floor
}

// CheckCap refuses an enabled storage cap larger than the free space of the
// data dir's disk plus the bytes storage already holds there. Install,
// `config set` and the settings API run it before a cap is written.
func CheckCap(opts Options) error {
	if !opts.Enabled {
		return nil
	}
	free, err := opts.FreeDisk()
	if err != nil {
		return fmt.Errorf("storage.max_bytes cannot be checked: free disk space is unavailable: %w", err)
	}
	stored, err := StoredBytes(opts.Dir)
	if err != nil {
		return fmt.Errorf("storage.max_bytes cannot be checked: %w", err)
	}
	if limit := addBytes(free, stored); opts.MaxBytes > limit {
		return &capRefusal{detail: fmt.Sprintf("storage.max_bytes %s is more than this disk can hold: %s free plus %s already stored (at most %d bytes)",
			FormatBytes(opts.MaxBytes), FormatBytes(free), FormatBytes(stored), limit)}
	}
	return nil
}

// CheckCaps checks the caps of several nodes on one machine together: nodes
// whose storage directories share a disk may not add up to more than that
// disk can hold (free space plus what they already store). Each cap has
// passed CheckCap alone; this catches two that fit singly but not together.
func CheckCaps(all []Options) error {
	type diskTotal struct {
		cap, stored, free int64
		nodes             int
	}
	disks := map[uint64]*diskTotal{}
	var order []uint64
	for _, opts := range all {
		if !opts.Enabled {
			continue
		}
		id, err := DiskID(existingAncestor(opts.Dir))
		if err != nil {
			continue // no disk identity: CheckCap's per-node answer stands
		}
		free, err := opts.FreeDisk()
		if err != nil {
			return fmt.Errorf("storage.max_bytes cannot be checked: free disk space is unavailable: %w", err)
		}
		stored, err := StoredBytes(opts.Dir)
		if err != nil {
			return fmt.Errorf("storage.max_bytes cannot be checked: %w", err)
		}
		d := disks[id]
		if d == nil {
			d = &diskTotal{free: free}
			disks[id] = d
			order = append(order, id)
		}
		d.cap, d.stored, d.nodes = addBytes(d.cap, opts.MaxBytes), addBytes(d.stored, stored), d.nodes+1
	}
	for _, id := range order {
		d := disks[id]
		if d.nodes > 1 && d.cap > addBytes(d.free, d.stored) {
			return fmt.Errorf("storage.max_bytes of the %d nodes on one disk adds up to %s, more than that disk can hold: %s free plus %s already stored",
				d.nodes, FormatBytes(d.cap), FormatBytes(d.free), FormatBytes(d.stored))
		}
	}
	return nil
}

// SettingsWriteCheck refuses settings writes that leave enabled storage
// without its public HTTPS host or with an impossible disk cap.
func SettingsWriteCheck(keys []string, effective any) error {
	return settingsWriteCheck(keys, effective)
}

// ErrCapOverDisk marks a refusal because the cap is more than the disk can
// hold. An API caller is told only RefusalCapOverDisk for it, never the
// detailed text.
var ErrCapOverDisk = errors.New("storage cap is more than the disk can hold")

// RefusalCapOverDisk is the fixed wording for ErrCapOverDisk.
const RefusalCapOverDisk = "storage.max_bytes is more than this disk can hold"

// capRefusal is a CheckCap refusal: the detailed text for the local CLI, and
// ErrCapOverDisk for errors.Is.
type capRefusal struct{ detail string }

func (e *capRefusal) Error() string        { return e.detail }
func (e *capRefusal) Is(target error) bool { return target == ErrCapOverDisk }

func settingsWriteCheck(keys []string, effective any) error {
	storageTouched := false
	capTouched := false
	for _, key := range keys {
		if key == "storage.enabled" || key == "node.public_url" {
			storageTouched = true
		}
		if key == "storage.enabled" || key == "storage.max_bytes" {
			capTouched = true
		}
	}
	if !storageTouched && !capTouched {
		return nil
	}
	cfg, ok := effective.(*config.Config)
	if !ok {
		return errors.New("storage settings check: unexpected configuration type")
	}
	if storageTouched {
		if err := CheckPublicURL(cfg); err != nil {
			return err
		}
	}
	if capTouched {
		return CheckCap(OptionsFromConfig(cfg))
	}
	return nil
}

// StoredBytes is the size of every file under dir's objects directory: the
// content storage already holds on disk. A missing directory holds 0.
func StoredBytes(dir string) (int64, error) {
	var total int64
	root := filepath.Join(dir, objectsDirName)
	err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				return nil
			}
			return err
		}
		if !entry.Type().IsRegular() {
			return nil
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		total += info.Size()
		return nil
	})
	if err != nil {
		return 0, fmt.Errorf("measure stored files: %w", err)
	}
	return total, nil
}

// addBytes adds two non-negative byte counts, saturating at the int64 limit.
func addBytes(a, b int64) int64 {
	if a > math.MaxInt64-b {
		return math.MaxInt64
	}
	return a + b
}

// existingAncestor returns path, or its nearest parent that exists, so free
// space can be read before the data dir is created at install.
func existingAncestor(path string) string {
	for {
		if _, err := os.Stat(path); err == nil {
			return path
		}
		parent := filepath.Dir(path)
		if parent == path {
			return path
		}
		path = parent
	}
}
