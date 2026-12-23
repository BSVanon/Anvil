package main

import (
	"github.com/BSVanon/Anvil/internal/config"
	"github.com/BSVanon/Anvil/internal/storage"
)

// settingsWriteCheck vets a settings write before it commits: a storage cap
// the disk cannot hold is refused, and so is an ops.alert_label the load would
// ignore. Both anvil config set and PATCH /admin/settings use it.
func settingsWriteCheck(keys []string, effective any) error {
	if err := storage.SettingsWriteCheck(keys, effective); err != nil {
		return err
	}
	return config.AlertLabelWriteCheck(keys, effective)
}
