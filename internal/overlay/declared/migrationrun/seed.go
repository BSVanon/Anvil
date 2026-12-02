package migrationrun

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"syscall"

	"github.com/BSVanon/Anvil/internal/overlay/declared"
	"github.com/BSVanon/Anvil/internal/overlay/declared/admission"
	declaredlookup "github.com/BSVanon/Anvil/internal/overlay/declared/lookup"
	migrationdata "github.com/BSVanon/Anvil/internal/overlay/declared/migration"
	"github.com/BSVanon/Anvil/internal/overlay/declared/operations"
	anvilstorage "github.com/BSVanon/Anvil/internal/overlay/storage"
	"github.com/BSVanon/Anvil/internal/overlay/v3engine"
	"github.com/BSVanon/Anvil/internal/sitesfile"
	"github.com/syndtr/goleveldb/leveldb"
)

const (
	markerName       = ".v390-declared-topic-migration"
	reindexErrorCode = "declared_migration_reindex_failed"
)

var beforeMarkerWrite func() error

// SeedOptions are the boot-time inputs for the one-shot declaration migration.
type SeedOptions struct {
	DataDir        string
	OverlayExisted bool
	Store          *anvilstorage.Storage
	DB             *leveldb.DB
	TopicMaxBytes  int64
	Logger         *slog.Logger
}

// SeedResult reports whether this boot performed migration work.
type SeedResult struct {
	Ran             bool
	Upgrade         bool
	ReindexFailures []string
}

type embeddedDeclaration struct {
	data []byte
	decl *declared.Declaration
}

// MarkerPath returns the data-directory marker used to make removal sticky.
func MarkerPath(dataDir string) string { return filepath.Join(dataDir, markerName) }

// Seed installs and indexes the embedded declarations once for an upgraded
// data directory. Fresh data directories receive only the completion marker.
func Seed(ctx context.Context, options SeedOptions) (SeedResult, error) {
	result := SeedResult{ReindexFailures: make([]string, 0)}
	if options.DataDir == "" || options.Store == nil || options.DB == nil {
		return result, errors.New("declared migration inputs are unavailable")
	}
	if info, err := os.Lstat(MarkerPath(options.DataDir)); err == nil {
		if !info.Mode().IsRegular() {
			return result, errors.New("declared migration marker is not a regular file")
		}
		return result, nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return result, fmt.Errorf("inspect declared migration marker: %w", err)
	}
	items, err := embeddedDeclarations()
	if err != nil {
		return result, err
	}
	result.Ran = true
	result.Upgrade = options.OverlayExisted
	if !result.Upgrade {
		for _, item := range items {
			hasOutputs, seekErr := options.Store.HasTopicOutputs(ctx, item.decl.Manager)
			if seekErr != nil {
				return result, seekErr
			}
			if hasOutputs {
				result.Upgrade = true
				break
			}
		}
	}
	if result.Upgrade {
		if err := installAndReindex(ctx, options, items, &result); err != nil {
			return result, err
		}
	}
	if beforeMarkerWrite != nil {
		if err := beforeMarkerWrite(); err != nil {
			return result, err
		}
	}
	if err := writeMarker(options.DataDir); err != nil {
		return result, err
	}
	return result, nil
}

func embeddedDeclarations() ([]embeddedDeclaration, error) {
	entries, err := migrationdata.FS.ReadDir(".")
	if err != nil {
		return nil, fmt.Errorf("read embedded declarations: %w", err)
	}
	items := make([]embeddedDeclaration, 0, len(entries))
	for _, entry := range entries {
		if entry.IsDir() || filepath.Ext(entry.Name()) != ".json" {
			continue
		}
		data, err := migrationdata.FS.ReadFile(entry.Name())
		if err != nil {
			return nil, fmt.Errorf("read embedded declaration: %w", err)
		}
		declaration, err := declared.Parse(data)
		if err != nil {
			return nil, fmt.Errorf("parse embedded declaration: %w", err)
		}
		items = append(items, embeddedDeclaration{data: data, decl: declaration})
	}
	if len(items) != 3 {
		return nil, fmt.Errorf("embedded declaration count is %d, want 3", len(items))
	}
	return items, nil
}

func installAndReindex(ctx context.Context, options SeedOptions, items []embeddedDeclaration, result *SeedResult) error {
	topicsDir := filepath.Join(options.DataDir, "topics")
	for _, item := range items {
		if _, _, err := operations.Add(item.data, topicsDir, v3engine.ReservedTopicNames()); err != nil {
			return fmt.Errorf("install migrated declaration: %w", err)
		}
	}
	logger := options.Logger
	if logger == nil {
		logger = slog.Default()
	}
	for _, item := range items {
		manager := admission.NewTopicManager(item.decl, logger)
		sum := sha256.Sum256(item.data)
		fingerprint := hex.EncodeToString(sum[:])
		service, err := declaredlookup.New(item.decl, options.DB, manager, declaredlookup.Options{
			Namespace: v3engine.DeclaredNamespace(item.decl.Manager, fingerprint), TopicMaxBytes: options.TopicMaxBytes,
		})
		if err == nil {
			var source *operations.ReindexSource
			source, err = operations.NewReindexSource(options.Store, item.decl)
			if err == nil {
				err = service.Reindex(ctx, source)
			}
		}
		if err == nil {
			continue
		}
		_ = v3engine.DeleteDeclaredNamespaces(context.Background(), options.DB, item.decl.Manager, "")
		result.ReindexFailures = append(result.ReindexFailures, item.decl.Manager)
		logger.Warn("declared topic migration reindex failed", "manager", item.decl.Manager, "code", reindexErrorCode)
	}
	return nil
}

func writeMarker(dataDir string) error {
	info, err := os.Stat(dataDir)
	if err != nil {
		return fmt.Errorf("stat data directory: %w", err)
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return errors.New("stat data directory owner")
	}
	if err := sitesfile.AtomicWriteFile(MarkerPath(dataDir), []byte("complete\n"), fs.FileMode(0o640), int(stat.Uid), int(stat.Gid)); err != nil {
		return fmt.Errorf("write declared migration marker: %w", err)
	}
	return nil
}
