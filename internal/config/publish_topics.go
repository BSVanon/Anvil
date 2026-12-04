package config

import (
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"github.com/BSVanon/Anvil/internal/overlay/declared/operations"
	"github.com/BSVanon/Anvil/internal/overlay/publication"
)

// warnUnhostedPublishTopics gives doctor and daemon startup a stable warning
// for valid names that are not hosted yet. Declarations can arrive later, so
// this is advisory rather than a configuration error.
func warnUnhostedPublishTopics(cfg *Config) {
	if len(cfg.Overlay.PublishTopics) == 0 {
		return
	}
	hosted := make(map[string]struct{})
	for _, manager := range cfg.Overlay.BuiltinTopics {
		hosted[manager] = struct{}{}
		if suffix, ok := strings.CutPrefix(manager, "tm_"); ok {
			hosted["ls_"+suffix] = struct{}{}
		}
	}
	state := operations.List(filepath.Join(cfg.Node.DataDir, "topics"), nil)
	for _, entry := range state.Loaded {
		hosted[entry.Manager] = struct{}{}
		hosted[entry.Service] = struct{}{}
	}
	for _, name := range cfg.Overlay.PublishTopics {
		if _, ok := hosted[name]; !ok {
			cfg.addWarning(fmt.Sprintf("overlay.publish_topics: %q is not hosted and will not be advertised", name))
		}
	}
}

// warnPendingPublicationDelivery lets doctor surface durable tracker delivery
// that has remained incomplete for more than an hour.
func warnPendingPublicationDelivery(cfg *Config) {
	count, err := publication.PendingOlderThan(cfg.Node.DataDir, publication.WarningAge, time.Now())
	if err != nil || count == 0 {
		return
	}
	cfg.addWarning(fmt.Sprintf("overlay.publish_topics: %d advertisement delivery transaction(s) have been pending for more than one hour", count))
}
