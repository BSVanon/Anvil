package gateway

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/fsutil"
	"github.com/BSVanon/Anvil/internal/sitesfile"
)

func TestGatewaySiteConfigInventoryFirstStart(t *testing.T) {
	old := sitesfile.Entry{Kind: "domain", Value: configTestHost}
	newSite := sitesfile.Entry{Kind: "domain", Value: "added.example.org"}
	origin := sitesfile.Entry{Kind: "origin", Value: testOutpoint(1200, 0)}
	path := filepath.Join(t.TempDir(), "gateway", "site_config_inventory.json")
	started := time.Now().Unix()
	calls := 0
	writer := func(got string, data []byte, opts fsutil.WriteOptions) error {
		calls++
		if got != path || opts.Perm != 0o600 || opts.UID != -1 || opts.GID != -1 {
			t.Fatalf("write = %s, %+v", got, opts)
		}
		return fsutil.WriteFileAtomic(got, data, opts)
	}
	inv := LoadOrCreateInventory(path, []sitesfile.Entry{
		{Kind: old.Kind, Value: strings.ToUpper(old.Value)}, origin, old,
	}, writer)
	if calls != 1 || len(inv.Issues()) != 0 || inv.Applies(old, nil) || inv.Applies(origin, nil) || !inv.Applies(newSite, nil) {
		t.Fatalf("first start = %+v after %d writes", inv, calls)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var stored struct {
		Schema   int      `json:"schema"`
		Created  int64    `json:"created"`
		Existing []string `json:"existing"`
	}
	if err := json.Unmarshal(raw, &stored); err != nil || stored.Schema != 1 ||
		stored.Created < started || stored.Created > time.Now().Unix() || !reflect.DeepEqual(stored.Existing, []string{origin.Value, old.Value}) {
		t.Fatalf("inventory = %s (%v)", raw, err)
	}
	stat, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if stat.Mode().Perm() != 0o600 {
		t.Fatalf("mode = %o, want 0600", stat.Mode().Perm())
	}
	reopened := LoadOrCreateInventory(path, []sitesfile.Entry{newSite}, writer)
	if calls != 1 || len(reopened.Issues()) != 0 || reopened.Applies(old, nil) || !reopened.Applies(newSite, nil) ||
		!reopened.Applies(old, []string{old.Value}) {
		t.Fatalf("reopened = %+v after %d writes", reopened, calls)
	}
}

func TestGatewaySiteConfigInventoryEmpty(t *testing.T) {
	path := filepath.Join(t.TempDir(), "site_config_inventory.json")
	inv := LoadOrCreateInventory(path, nil, nil)
	data, err := os.ReadFile(path)
	if err != nil || !strings.Contains(string(data), `"existing":[]`) || len(inv.Issues()) != 0 {
		t.Fatalf("empty inventory = %s, %+v (%v)", data, inv, err)
	}
	entry := sitesfile.Entry{Kind: "domain", Value: configTestHost}
	if reopened := LoadOrCreateInventory(path, []sitesfile.Entry{entry}, nil); !reopened.Applies(entry, nil) {
		t.Fatalf("new site marked existing: %+v", reopened)
	}
}

func TestGatewaySiteConfigInventoryFaults(t *testing.T) {
	entry := sitesfile.Entry{Kind: "domain", Value: configTestHost}
	entries := []sitesfile.Entry{entry}
	t.Run("failed write", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "inventory.json")
		calls := 0
		inv := LoadOrCreateInventory(path, entries, func(string, []byte, fsutil.WriteOptions) error {
			calls++
			return errors.New("write failed")
		})
		if calls != 1 || inv.Applies(entry, nil) {
			t.Fatalf("site marked new after failed write: %+v", inv)
		}
		requireSiteIssue(t, inv.Issues(), "inventory_unwritten")
		retry := LoadOrCreateInventory(path, entries, nil)
		if len(retry.Issues()) != 0 || retry.Applies(entry, nil) {
			t.Fatalf("retry = %+v", retry)
		}
	})
	t.Run("uncertain", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "inventory.json")
		inv := LoadOrCreateInventory(path, entries, func(path string, data []byte, options fsutil.WriteOptions) error {
			options.Before = func(step fsutil.WriteStep) error {
				if step == fsutil.WriteDirSync {
					return errors.New("directory sync failed")
				}
				return nil
			}
			return fsutil.WriteFileAtomic(path, data, options)
		})
		if len(inv.Issues()) != 0 || inv.Applies(entry, nil) {
			t.Fatalf("uncertain write = %+v", inv)
		}
		reopened := LoadOrCreateInventory(path, nil, nil)
		if reopened.Applies(entry, nil) {
			t.Fatalf("uncertain file not reused: %+v", reopened)
		}
	})
	for name, raw := range map[string]string{
		"corrupt JSON":       "{broken",
		"unsupported schema": `{"schema":2,"created":1,"existing":[]}`,
		"missing entries":    `{"schema":1,"created":1}`,
		"invalid entry":      `{"schema":1,"created":1,"existing":["a_b"]}`,
	} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "inventory.json")
			if err := os.WriteFile(path, []byte(raw), 0o600); err != nil {
				t.Fatal(err)
			}
			inv := LoadOrCreateInventory(path, entries, nil)
			requireSiteIssue(t, inv.Issues(), "inventory_reset")
			if inv.Applies(entry, nil) {
				t.Fatalf("reset marked the current site new: %+v", inv)
			}
			backup, err := os.ReadFile(path + ".bad")
			if err != nil || string(backup) != raw {
				t.Fatalf("backup = %s (%v)", backup, err)
			}
			reopened := LoadOrCreateInventory(path, nil, nil)
			if len(reopened.Issues()) != 0 || reopened.Applies(entry, nil) {
				t.Fatalf("rebuilt file = %+v", reopened)
			}
		})
	}
}

func TestGatewaySiteConfigInventoryStrictRecord(t *testing.T) {
	entry := sitesfile.Entry{Kind: "domain", Value: configTestHost}
	for name, raw := range map[string]string{
		"two existing members": `{"schema":1,"created":1,"existing":["` + configTestHost + `"],"existing":[]}`,
		"nested duplicate":     `{"schema":1,"created":1,"existing":[],"extra":[{"key":0,"key":1}]}`,
		"trailing object":      `{"schema":1,"created":1,"existing":[]} {}`,
	} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "inventory.json")
			if err := os.WriteFile(path, []byte(raw), 0o600); err != nil {
				t.Fatal(err)
			}
			inv := LoadOrCreateInventory(path, []sitesfile.Entry{entry}, nil)
			requireSiteIssue(t, inv.Issues(), "inventory_reset")
			backup, err := os.ReadFile(path + ".bad")
			if err != nil || string(backup) != raw || inv.Applies(entry, nil) {
				t.Fatalf("reset result = %+v, backup = %q (%v)", inv, backup, err)
			}
			reopened := LoadOrCreateInventory(path, nil, nil)
			if len(reopened.Issues()) != 0 || reopened.Applies(entry, nil) {
				t.Fatalf("rebuilt file = %+v", reopened)
			}
		})
	}
}

func TestGatewaySiteConfigInventoryOverlappingFirstOpen(t *testing.T) {
	entry := sitesfile.Entry{Kind: "domain", Value: configTestHost}
	path := filepath.Join(t.TempDir(), "inventory.json")
	enteredWriter, releaseWriter := make(chan struct{}), make(chan struct{})
	first, second := make(chan *Inventory, 1), make(chan *Inventory, 1)
	go func() {
		first <- LoadOrCreateInventory(path, []sitesfile.Entry{entry}, func(path string, data []byte, opts fsutil.WriteOptions) error {
			close(enteredWriter)
			<-releaseWriter
			return fsutil.WriteFileAtomic(path, data, opts)
		})
	}()
	<-enteredWriter
	secondStarted, secondWriter := make(chan struct{}), make(chan struct{}, 1)
	go func() {
		close(secondStarted)
		second <- LoadOrCreateInventory(path, nil, func(path string, data []byte, opts fsutil.WriteOptions) error {
			secondWriter <- struct{}{}
			return fsutil.WriteFileAtomic(path, data, opts)
		})
	}()
	<-secondStarted
	var secondInv *Inventory
	select {
	case <-secondWriter:
		t.Error("second opener reached its writer before the first published")
		// Let the second write finish while the first writer is still paused.
		secondInv = <-second
	case <-time.After(150 * time.Millisecond):
	}
	close(releaseWriter)
	if secondInv == nil {
		secondInv = <-second
	}
	for _, inv := range []*Inventory{<-first, secondInv} {
		if inv.Applies(entry, nil) {
			t.Errorf("overlapping open did not return the first snapshot: %+v", inv)
		}
	}
	if inv := LoadOrCreateInventory(path, nil, nil); inv.Applies(entry, nil) {
		t.Fatalf("reopen lost the first snapshot: %+v", inv)
	}
}

func TestGatewaySiteConfigInventoryIndependentPaths(t *testing.T) {
	entry := sitesfile.Entry{Kind: "domain", Value: configTestHost}
	dir := t.TempDir()
	published := filepath.Join(dir, "published.json")
	if inv := LoadOrCreateInventory(published, []sitesfile.Entry{entry}, nil); len(inv.Issues()) != 0 {
		t.Fatalf("could not publish inventory: %+v", inv.Issues())
	}

	writerStarted, releaseWriter, writerDone := make(chan struct{}), make(chan struct{}), make(chan struct{})
	pending := filepath.Join(dir, "pending.json")
	go func() {
		defer close(writerDone)
		LoadOrCreateInventory(pending, nil, func(path string, data []byte, opts fsutil.WriteOptions) error {
			close(writerStarted)
			<-releaseWriter
			return fsutil.WriteFileAtomic(path, data, opts)
		})
	}()
	select {
	case <-writerStarted:
	case <-writerDone:
		t.Fatal("open did not reach the writer")
	}

	reopened := make(chan *Inventory, 1)
	go func() { reopened <- LoadOrCreateInventory(published, nil, nil) }()
	var inv *Inventory
	select {
	case inv = <-reopened:
	case <-time.After(time.Second):
	}
	close(releaseWriter)
	<-writerDone
	if inv == nil {
		<-reopened
		t.Fatal("published inventory open waited for the writer to a different path")
	}
	if inv.Applies(entry, nil) || len(inv.Issues()) != 0 {
		t.Fatalf("open did not return the published snapshot: %+v", inv)
	}
}
