package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/BSVanon/Anvil/internal/config"
	anviloverlay "github.com/BSVanon/Anvil/internal/overlay"
	"github.com/BSVanon/Anvil/internal/overlay/declared"
	"github.com/BSVanon/Anvil/internal/overlay/declared/admission"
	declaredlookup "github.com/BSVanon/Anvil/internal/overlay/declared/lookup"
	"github.com/BSVanon/Anvil/internal/overlay/declared/operations"
	anvilstorage "github.com/BSVanon/Anvil/internal/overlay/storage"
	"github.com/BSVanon/Anvil/internal/overlay/v3engine"
)

func runTopicOffline(command, manager string, cfg *config.Config, topicsDir string) error {
	if v3engine.IsBuiltinTopic(manager) {
		return errors.New("offline topic prune and reindex are unavailable for built-in topics")
	}
	if declared.NameExceedsFileLimit(manager) {
		return declared.InvalidNameError()
	}
	if !operations.IsManagerName(manager) {
		return errors.New("manager name is invalid")
	}
	if command == "prune" {
		if _, err := os.Lstat(filepath.Join(topicsDir, manager+".json")); err == nil {
			return errors.New("remove the declaration file before pruning")
		} else if !errors.Is(err, os.ErrNotExist) {
			return errors.New("cannot inspect declaration file")
		}
	}
	directory, err := anviloverlay.NewDirectory(filepath.Join(cfg.Node.DataDir, "overlay"))
	if err != nil {
		return errors.New("lookup database is locked; stop the daemon first")
	}
	defer directory.Close()

	store := anvilstorage.New(directory.DB())
	if command == "prune" {
		if err := v3engine.DeleteDeclaredNamespaces(context.Background(), directory.DB(), manager, ""); err != nil {
			return errors.New("cannot remove declared indexes")
		}
		return store.DeleteTopic(context.Background(), manager)
	}
	loaded, _ := declared.LoadDir(topicsDir, v3engine.ReservedTopicNames())
	var installed *declared.Loaded
	for _, item := range loaded {
		if item.Decl.Manager == manager {
			copy := item
			installed = &copy
			break
		}
	}
	if installed == nil {
		return fmt.Errorf("declaration %q is not installed", manager)
	}
	topicManager := admission.NewTopicManager(installed.Decl)
	service, err := declaredlookup.New(installed.Decl, directory.DB(), topicManager, declaredlookup.Options{
		Namespace: v3engine.DeclaredNamespace(manager, installed.Fingerprint), TopicMaxBytes: cfg.Overlay.TopicMaxBytes,
		Storage: store,
	})
	if err != nil {
		return errors.New("cannot open declared index")
	}
	source, err := operations.NewReindexSource(store, installed.Decl)
	if err != nil {
		return errors.New("cannot create declared index source")
	}
	if err := service.Reindex(context.Background(), source); err != nil {
		return errors.New("declared index rebuild failed")
	}
	_, sizeErr := store.RebuildTopicSize(context.Background(), manager)
	if err := v3engine.DeleteDeclaredNamespaces(context.Background(), directory.DB(), manager, installed.Fingerprint); err != nil {
		return errors.New("cannot remove obsolete declared indexes")
	}
	if sizeErr != nil {
		return errors.New("declared topic size rebuild failed")
	}
	return nil
}
