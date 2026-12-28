package gateway

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/BSVanon/Anvil/internal/fsutil"
	"github.com/BSVanon/Anvil/internal/sitesfile"
)

// Inventory records sites that were already served when the feature became
// available. It is loaded once at startup.
type Inventory struct {
	existing            []string
	issues              []SiteConfigIssue
	incompleteAllowlist bool
}

type inventoryFile struct {
	Schema   int      `json:"schema"`
	Created  int64    `json:"created"`
	Existing []string `json:"existing"`
}

type inventoryOpenLock struct {
	sync.Mutex
	users int
}

var inventoryOpenLocks = struct {
	sync.Mutex
	byPath map[string]*inventoryOpenLock
}{byPath: make(map[string]*inventoryOpenLock)}

func lockInventoryOpen(path string) func() {
	key, err := filepath.Abs(path)
	if err != nil {
		key = filepath.Clean(path)
	}
	inventoryOpenLocks.Lock()
	lock := inventoryOpenLocks.byPath[key]
	if lock == nil {
		lock = &inventoryOpenLock{}
		inventoryOpenLocks.byPath[key] = lock
	}
	// Retain the lock while any caller holds it or is waiting for it.
	lock.users++
	inventoryOpenLocks.Unlock()

	lock.Lock()
	return func() {
		lock.Unlock()
		inventoryOpenLocks.Lock()
		lock.users--
		if lock.users == 0 {
			delete(inventoryOpenLocks.byPath, key)
		}
		inventoryOpenLocks.Unlock()
	}
}

// LoadOrCreateInventory opens the existing snapshot or persists the current
// sites. A nil writer uses fsutil.WriteFileAtomic.
func LoadOrCreateInventory(path string, entries []sitesfile.Entry, write func(string, []byte, fsutil.WriteOptions) error) *Inventory {
	existing := make([]string, 0, len(entries))
	for _, entry := range entries {
		existing = append(existing, strings.ToLower(entry.Value))
	}
	return loadOrCreateInventory(path, existing, true, write)
}

// LoadOrCreateInventoryFromSnapshot opens the inventory at startup. Only a
// snapshot from a successful allowlist load can seed a new inventory.
func LoadOrCreateInventoryFromSnapshot(path string, snapshot *Snapshot) *Inventory {
	if snapshot.Generation() == 0 {
		return loadOrCreateInventory(path, nil, false, nil)
	}
	return loadOrCreateInventory(path, append(snapshot.Domains(), snapshot.Origins()...), true, nil)
}

func loadOrCreateInventory(path string, existing []string, complete bool, write func(string, []byte, fsutil.WriteOptions) error) *Inventory {
	unlock := lockInventoryOpen(path)
	defer unlock()

	raw, err := os.ReadFile(path)
	if err == nil {
		if stored, ok := parseInventory(raw); ok {
			return &Inventory{existing: stored.Existing}
		}
	}

	if !complete {
		inv := &Inventory{incompleteAllowlist: true}
		inv.markUnwritten()
		return inv
	}
	slices.Sort(existing)
	inv := &Inventory{existing: slices.Compact(existing)}
	if !errors.Is(err, os.ErrNotExist) {
		inv.issues = append(inv.issues, SiteConfigIssue{Code: "inventory_reset", Count: 1})
		if err := os.Rename(path, path+".bad"); err != nil {
			inv.markUnwritten()
			return inv
		}
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		inv.markUnwritten()
		return inv
	}
	if write == nil {
		write = fsutil.WriteFileAtomic
	}
	data, err := json.Marshal(inventoryFile{Schema: 1, Created: time.Now().Unix(), Existing: inv.existing})
	if err != nil {
		inv.markUnwritten()
		return inv
	}
	err = write(path, data, fsutil.WriteOptions{Perm: 0o600, UID: -1, GID: -1})
	if fsutil.Classify(err) == fsutil.NotWritten {
		inv.markUnwritten()
	}
	return inv
}

func parseInventory(raw []byte) (inventoryFile, bool) {
	// Inventories list every site, so the site config file's byte and token
	// limits do not apply. Retain encoding/json's maximum nesting depth.
	fields, issue := parseStrictJSONObject(raw, 10_000, len(raw))
	if issue != "" || fields["schema"] != json.Number("1") {
		return inventoryFile{}, false
	}
	createdNumber, createdOK := fields["created"].(json.Number)
	entries, entriesOK := fields["existing"].([]any)
	if !createdOK || !entriesOK {
		return inventoryFile{}, false
	}
	created, err := createdNumber.Int64()
	if err != nil {
		return inventoryFile{}, false
	}
	file := inventoryFile{Schema: 1, Created: created, Existing: make([]string, len(entries))}
	for i, value := range entries {
		entry, ok := value.(string)
		if !ok {
			return inventoryFile{}, false
		}
		file.Existing[i] = entry
	}
	return file, file.valid()
}

func (file inventoryFile) valid() bool {
	if file.Schema != 1 || file.Created <= 0 || file.Existing == nil {
		return false
	}
	for i, value := range file.Existing {
		entry, err := sitesfile.ParseEntry(value)
		if err != nil || entry.Value != value || i > 0 && file.Existing[i-1] >= value {
			return false
		}
	}
	return true
}

func (inv *Inventory) markUnwritten() {
	if inv != nil {
		inv.issues = append(inv.issues, SiteConfigIssue{Code: "inventory_unwritten", Count: 1})
	}
}

// Issues returns fixed diagnostics about opening the inventory.
func (inv *Inventory) Issues() []SiteConfigIssue {
	if inv == nil {
		return nil
	}
	return slices.Clone(inv.issues)
}

// Applies allows new sites and explicitly enabled existing entries on a clean
// start. If the inventory was never loaded, only explicit enablement applies.
func (inv *Inventory) Applies(entry sitesfile.Entry, enabled []string) bool {
	if inv == nil {
		return slices.Contains(enabled, entry.Value)
	}
	if inv.incompleteAllowlist {
		return false
	}
	_, existing := slices.BinarySearch(inv.existing, entry.Value)
	return !existing || len(inv.issues) == 0 && slices.Contains(enabled, entry.Value)
}
