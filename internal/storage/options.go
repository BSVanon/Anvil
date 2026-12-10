package storage

import (
	"crypto/rand"
	"os"
	"path/filepath"
	"time"

	"github.com/BSVanon/Anvil/internal/config"
	base58 "github.com/bsv-blockchain/go-sdk/compat/base58"
)

// DirName is the storage directory inside the node's data dir.
const DirName = "storage"

// objectIDBytes is the random length of an object ID, as the reference
// storage server uses (base58 of 16 random bytes).
const objectIDBytes = 16

// Options are the storage settings the store enforces.
type Options struct {
	// Dir is <data_dir>/storage.
	Dir string
	// Enabled mirrors storage.enabled; the store is opened only when set.
	Enabled             bool
	Draining            bool
	MaxBytes            int64
	MinFreeBytes        int64
	MaxObjectBytes      int64
	MinRetentionMinutes int64
	MaxRetentionMinutes int64
	UploadWindowMinutes int64
	// PricePerGBMonthSats mirrors storage.price_per_gb_month_sats: the rate
	// customer uploads and renewals pay (RatePricer). 0 is the operator's
	// subsidy.
	PricePerGBMonthSats int64
	// Now is the clock (tests set it). Default time.Now.
	Now func() time.Time
	// FreeBytes answers the free bytes of the filesystem holding path.
	// Default DiskFree.
	FreeBytes func(path string) (int64, error)
	// Remove deletes expired content. Tests replace it to exercise failures.
	Remove func(path string) error
	// BeforeCommit and TakedownFailpoint are deterministic crash hooks used by
	// storage recovery tests. Production options leave both nil.
	BeforeCommit      func()
	TakedownFailpoint func(string) error
}

// OptionsFromConfig derives the store options from a parsed configuration.
func OptionsFromConfig(cfg *config.Config) Options {
	c := cfg.Storage
	return Options{
		Dir: filepath.Join(cfg.Node.DataDir, DirName), Enabled: c.Enabled, Draining: c.Draining,
		MaxBytes: c.MaxBytes, MinFreeBytes: c.MinFreeBytes, MaxObjectBytes: c.MaxObjectBytes,
		MinRetentionMinutes: c.MinRetentionMinutes, MaxRetentionMinutes: c.MaxRetentionMinutes,
		UploadWindowMinutes: c.UploadWindowMinutes, PricePerGBMonthSats: c.PricePerGBMonthSats,
	}
}

func (o Options) normalized() Options {
	if o.UploadWindowMinutes <= 0 {
		o.UploadWindowMinutes = 60
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	if o.FreeBytes == nil {
		o.FreeBytes = DiskFree
	}
	if o.Remove == nil {
		o.Remove = os.Remove
	}
	return o
}

// FreeDisk answers the free bytes of the filesystem holding the storage
// directory, or of its nearest existing parent before it is created.
func (o Options) FreeDisk() (int64, error) {
	return o.normalized().FreeBytes(existingAncestor(o.Dir))
}

// newObjectID returns a fresh random object ID.
func newObjectID() (string, error) {
	buf := make([]byte, objectIDBytes)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return base58.Encode(buf), nil
}

// NewObjectID returns a canonical random storage object identifier.
func NewObjectID() (string, error) { return newObjectID() }

// validObjectID reports whether id has the shape of an object ID: base58
// that decodes to 16 bytes.
func validObjectID(id string) bool {
	if id == "" || len(id) > 32 {
		return false
	}
	raw, err := base58.Decode(id)
	return err == nil && len(raw) == objectIDBytes && base58.Encode(raw) == id
}

// ValidObjectID reports whether id is a canonical storage object identifier.
func ValidObjectID(id string) bool { return validObjectID(id) }
