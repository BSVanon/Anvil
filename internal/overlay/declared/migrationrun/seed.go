package migrationrun

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"

	"github.com/BSVanon/Anvil/internal/overlay/declared"
	"github.com/BSVanon/Anvil/internal/overlay/declared/admission"
	declaredlookup "github.com/BSVanon/Anvil/internal/overlay/declared/lookup"
	migrationdata "github.com/BSVanon/Anvil/internal/overlay/declared/migration"
	"github.com/BSVanon/Anvil/internal/overlay/declared/operations"
	anvilstorage "github.com/BSVanon/Anvil/internal/overlay/storage"
	"github.com/BSVanon/Anvil/internal/overlay/v3engine"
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
	DowngradeWrite  bool
	ReindexSkipped  int
	ReindexFailures []string
	Refused         []declared.Refused
	Pending         []string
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
	result := SeedResult{ReindexFailures: make([]string, 0), Refused: make([]declared.Refused, 0)}
	if options.DataDir == "" || options.Store == nil || options.DB == nil {
		return result, errors.New("declared migration inputs are unavailable")
	}
	items, err := embeddedDeclarations()
	if err != nil {
		return result, err
	}
	state, found, err := readMarker(options.DataDir)
	if err != nil {
		return result, err
	}
	if found {
		markerChanged := false
		if len(state.Pending) != 0 && !seedConflictsUnchanged(filepath.Join(options.DataDir, "topics"), state.Refused) {
			pending := make([]embeddedDeclaration, 0, len(state.Pending))
			for _, manager := range state.Pending {
				for _, item := range items {
					if item.decl.Manager == manager {
						pending = append(pending, item)
						break
					}
				}
			}
			result.Ran, result.Upgrade = true, true
			if err := installAndReindex(ctx, options, pending, &result); err != nil {
				return result, err
			}
			state.Refused = append([]declared.Refused(nil), result.Refused...)
			state.Pending = append([]string(nil), result.Pending...)
			state.Status = "complete"
			if len(state.Refused) != 0 {
				state.Status = "complete_with_refusals"
			}
			markerChanged = true
		} else {
			result.Refused = append(result.Refused, state.Refused...)
			result.Pending = append(result.Pending, state.Pending...)
		}
		previousDigest := state.LegacyDigest
		changed, err := refreshDowngradeFence(ctx, options.DB, items, &state)
		if err != nil {
			return result, fmt.Errorf("check retired lookup indexes: %w", err)
		}
		result.DowngradeWrite = changed
		if changed || previousDigest != state.LegacyDigest || markerChanged {
			if err := writeMarker(options.DataDir, state); err != nil {
				return result, err
			}
		}
		return result, nil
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
	legacy, err := digestLegacyLookups(ctx, options.DB)
	if err != nil {
		return result, fmt.Errorf("record retired lookup indexes: %w", err)
	}
	state = markerState{Status: "complete", LegacyDigest: legacy.Digest, Refused: result.Refused, Pending: result.Pending}
	if len(result.Refused) != 0 {
		state.Status = "complete_with_refusals"
	}
	if beforeMarkerWrite != nil {
		if err := beforeMarkerWrite(); err != nil {
			return result, err
		}
	}
	if err := writeMarker(options.DataDir, state); err != nil {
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
	existing := operations.List(topicsDir, v3engine.ReservedTopicNames())
	installed := make([]embeddedDeclaration, 0, len(items))
	for _, item := range items {
		var conflict *operations.Entry
		for i := range existing.Loaded {
			candidate := &existing.Loaded[i]
			if candidate.Manager == item.decl.Manager || candidate.Service == item.decl.Service {
				conflict = candidate
				break
			}
		}
		if conflict != nil {
			sum := sha256.Sum256(item.data)
			if conflict.Manager != item.decl.Manager || conflict.Service != item.decl.Service || conflict.Fingerprint != hex.EncodeToString(sum[:]) {
				result.Refused = append(result.Refused, declared.Refused{
					File: conflict.File, Fingerprint: conflict.Fingerprint, Code: declared.CodeDuplicateName,
					Message: "manager or service name is claimed by a seeded declaration",
				})
				result.Pending = append(result.Pending, item.decl.Manager)
				continue
			}
		}
		refusedConflicts := seedRefusedConflicts(topicsDir, existing.Refused, item)
		if len(refusedConflicts) != 0 {
			result.Refused = append(result.Refused, refusedConflicts...)
			result.Pending = append(result.Pending, item.decl.Manager)
			continue
		}
		if _, _, err := operations.Add(item.data, topicsDir, v3engine.ReservedTopicNames()); err != nil {
			var refusal *operations.RefusalError
			if errors.As(err, &refusal) {
				result.Refused = append(result.Refused, declared.Refused{
					File: item.decl.Manager + ".json", Code: declared.Code(refusal.Code), Message: refusal.Message, Location: refusal.Location,
				})
				result.Pending = append(result.Pending, item.decl.Manager)
				continue
			}
			return fmt.Errorf("install migrated declaration: %w", err)
		}
		installed = append(installed, item)
	}
	logger := options.Logger
	if logger == nil {
		logger = slog.Default()
	}
	for _, item := range installed {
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
				result.ReindexSkipped += source.Skipped()
				if source.Skipped() > 0 {
					logger.Warn("declared topic migration reindex skipped unreadable records", "manager", item.decl.Manager, "skipped_records", source.Skipped())
				}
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

func seedConflictsUnchanged(topicsDir string, refused []declared.Refused) bool {
	state := operations.List(topicsDir, v3engine.ReservedTopicNames())
	for _, refusal := range refused {
		found := false
		for _, item := range state.Loaded {
			if item.File == refusal.File && item.Fingerprint == refusal.Fingerprint {
				found = true
				break
			}
		}
		for _, item := range state.Refused {
			if item.File == refusal.File && item.Fingerprint == refusal.Fingerprint {
				found = true
				break
			}
		}
		if !found {
			return false
		}
	}
	return len(refused) != 0
}

func seedRefusedConflicts(topicsDir string, refused []operations.Refusal, item embeddedDeclaration) []declared.Refused {
	conflicts := make([]declared.Refused, 0)
	for _, refusal := range refused {
		manager, service, ok := operations.RefusedNames(topicsDir, refusal)
		if !ok || (manager != item.decl.Manager && service != item.decl.Service) {
			continue
		}
		conflicts = append(conflicts, declared.Refused{
			File: refusal.File, Fingerprint: refusal.Fingerprint, Code: declared.Code(refusal.Code),
			Message: refusal.Message, Location: refusal.Location,
		})
	}
	return conflicts
}
