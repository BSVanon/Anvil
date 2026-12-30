package overlay

import (
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/BSVanon/Anvil/internal/store"
	"github.com/BSVanon/Anvil/pkg/brc"
	"github.com/syndtr/goleveldb/leveldb"
	levelstorage "github.com/syndtr/goleveldb/leveldb/storage"
	"github.com/syndtr/goleveldb/leveldb/util"
)

var (
	prefixSHIP = []byte("ship:") // ship:<topic>:<identity_prefix> → PeerEntry JSON
	prefixSLAP = []byte("slap:") // slap:<domain>:<identity_prefix> → ProviderEntry JSON
)

// DefaultSHIPTTL is the maximum age for SHIP entries before they're pruned.
// Entries refreshed by gossip or Bootstrap within this window survive.
const DefaultSHIPTTL = 6 * time.Hour

// PeerEntry is a discovered SHIP peer for a topic.
type PeerEntry struct {
	IdentityPub  string    `json:"identity_pub"`        // compressed pubkey hex
	Domain       string    `json:"domain"`              // e.g. "relay.example.com:8333"
	NodeName     string    `json:"node_name,omitempty"` // human-readable name from config
	Version      string    `json:"version,omitempty"`   // node software version (e.g. "0.5.1")
	Topic        string    `json:"topic"`               // e.g. "anvil:mainnet"
	TxID         string    `json:"txid"`                // on-chain tx or "self-registered" or "gossip"
	OutputIndex  int       `json:"output_index"`
	DiscoveredAt time.Time `json:"discovered_at"`
	LastSeen     time.Time `json:"last_seen"` // refreshed on every write (gossip, bootstrap)
}

// ProviderEntry is a discovered SLAP service provider.
type ProviderEntry struct {
	IdentityPub  string    `json:"identity_pub"`
	Domain       string    `json:"domain"`
	Provider     string    `json:"provider"` // e.g. "SHIP"
	TxID         string    `json:"txid"`
	OutputIndex  int       `json:"output_index"`
	DiscoveredAt time.Time `json:"discovered_at"`
}

// Directory stores and queries SHIP/SLAP token registrations discovered
// from the overlay network. Backed by LevelDB for persistence.
type Directory struct {
	db                  *leveldb.DB
	mu                  sync.RWMutex
	ttl                 time.Duration
	shipOriginWriteHook func()
	// shipLookupHook runs inside the topic lookup's read lock, between an
	// entry and its origin; tests use it to place a concurrent refresh there.
	shipLookupHook func()
}

// DirectoryOpener supplies a caller-owned backing store for the overlay database.
type DirectoryOpener func(string) (levelstorage.Storage, error)

// NewDirectory opens or creates an overlay directory.
func NewDirectory(path string, open ...DirectoryOpener) (*Directory, error) {
	if len(open) > 0 {
		if len(open) != 1 || open[0] == nil {
			return nil, fmt.Errorf("open overlay directory: expected one backing store")
		}
		backing, err := open[0](path)
		if err != nil {
			return nil, fmt.Errorf("open overlay directory: %w", err)
		}
		db, err := leveldb.Open(backing, nil)
		if err != nil {
			return nil, fmt.Errorf("open overlay directory: %w", err)
		}
		return &Directory{db: db, ttl: DefaultSHIPTTL}, nil
	}
	return NewDirectoryWithTTL(path, DefaultSHIPTTL)
}

// MessageBoxRecipientIndexMarker is invalidated on salvage so the lookup
// can rebuild secondary keys from the surviving primary records.
const MessageBoxRecipientIndexMarker = "lk_messagebox:recipient-index:v1"

// NewDirectoryWithTTL is NewDirectory with the age at which a gossip or chain
// SHIP entry expires; a test shortens it to age entries.
func NewDirectoryWithTTL(path string, ttl time.Duration) (*Directory, error) {
	db, _, err := store.OpenWithRecoveryStatus(path, nil, func() error {
		return markDirectorySalvage(path)
	})
	if err != nil {
		return nil, fmt.Errorf("open overlay directory: %w", err)
	}
	if err := finishDirectorySalvage(path, db); err != nil {
		return nil, fmt.Errorf("invalidate recovered overlay index: %w", errors.Join(err, db.Close()))
	}
	return &Directory{db: db, ttl: ttl}, nil
}

// Close closes the underlying LevelDB.
func (d *Directory) Close() error {
	return d.db.Close()
}

// DB returns the underlying LevelDB for shared use by the overlay engine.
func (d *Directory) DB() *leveldb.DB {
	return d.db
}

// AddSLAPProvider stores a SLAP provider entry, validated against BRC-42.
func (d *Directory) AddSLAPProvider(entry *ProviderEntry, script []byte) error {
	_, err := brc.ValidateSLAPToken(script)
	if err != nil {
		return fmt.Errorf("invalid SLAP token: %w", err)
	}

	data, err := json.Marshal(entry)
	if err != nil {
		return err
	}

	key := slapKey(entry.Domain, entry.IdentityPub)
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.db.Put(key, data, nil)
}

// LookupSHIPByTopic returns all SHIP peers registered for the given topic.
func (d *Directory) LookupSHIPByTopic(topic string) ([]*PeerEntry, error) {
	d.mu.RLock()
	defer d.mu.RUnlock()

	prefix := append(append([]byte{}, prefixSHIP...), []byte(topic+":")...)
	iter := d.db.NewIterator(util.BytesPrefix(prefix), nil)
	defer iter.Release()

	var results []*PeerEntry
	for iter.Next() {
		var entry PeerEntry
		if err := json.Unmarshal(iter.Value(), &entry); err != nil {
			continue
		}
		results = append(results, &entry)
	}
	return results, iter.Error()
}

// LookupSLAPByDomain returns all SLAP providers for a domain.
func (d *Directory) LookupSLAPByDomain(domain string) ([]*ProviderEntry, error) {
	d.mu.RLock()
	defer d.mu.RUnlock()

	prefix := append(append([]byte{}, prefixSLAP...), []byte(domain+":")...)
	iter := d.db.NewIterator(util.BytesPrefix(prefix), nil)
	defer iter.Release()

	var results []*ProviderEntry
	for iter.Next() {
		var entry ProviderEntry
		if err := json.Unmarshal(iter.Value(), &entry); err != nil {
			continue
		}
		results = append(results, &entry)
	}
	return results, iter.Error()
}

// CountSHIP returns the total number of SHIP entries.
func (d *Directory) CountSHIP() int {
	d.mu.RLock()
	defer d.mu.RUnlock()

	count := 0
	iter := d.db.NewIterator(util.BytesPrefix(prefixSHIP), nil)
	defer iter.Release()
	for iter.Next() {
		count++
	}
	return count
}

// ForEachSHIP iterates all SHIP registrations, calling fn for each.
// Satisfies gossip.OverlayDirectory interface.
func (d *Directory) ForEachSHIP(fn func(identity, domain, nodeName, version, topic string) bool) {
	d.mu.RLock()
	defer d.mu.RUnlock()

	iter := d.db.NewIterator(util.BytesPrefix(prefixSHIP), nil)
	defer iter.Release()
	for iter.Next() {
		var entry PeerEntry
		if err := json.Unmarshal(iter.Value(), &entry); err != nil {
			continue
		}
		if !fn(entry.IdentityPub, entry.Domain, entry.NodeName, entry.Version, entry.Topic) {
			break
		}
	}
}

func shipKey(topic, identityPub string) []byte {
	prefix := identityPub
	if len(prefix) > 16 {
		prefix = prefix[:16]
	}
	return append(append([]byte{}, prefixSHIP...), []byte(topic+":"+prefix)...)
}

func slapKey(domain, identityPub string) []byte {
	prefix := identityPub
	if len(prefix) > 16 {
		prefix = prefix[:16]
	}
	return append(append([]byte{}, prefixSLAP...), []byte(domain+":"+prefix)...)
}
