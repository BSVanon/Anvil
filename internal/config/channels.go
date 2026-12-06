package config

import (
	"fmt"
	"sort"

	"github.com/BurntSushi/toml"
)

type ChannelsConfig struct {
	Enabled            bool `toml:"enabled"`
	CloseMarginBlocks  int  `toml:"close_margin_blocks"`
	DefaultLockBlocks  int  `toml:"default_lock_blocks"`
	MaxLockBlocks      int  `toml:"max_lock_blocks"`
	MinFeeSatoshis     int  `toml:"min_fee_sats"`
	MinOutputSatoshis  int  `toml:"min_output_sats"`
	MaxPendingPerPayer int  `toml:"max_pending_per_payer"`
	MaxPending         int  `toml:"max_pending"`
	MaxChannels        int  `toml:"max_channels"`
	OpenExpirySeconds  int  `toml:"open_expiry_seconds"`
	MaxBEEFBytes       int  `toml:"max_beef_bytes"`
	StaleTipMinutes    int  `toml:"stale_tip_minutes"`
	TerminalKeepBlocks int  `toml:"terminal_keep_blocks"`
}

func finalizeChannels(cfg *ChannelsConfig) error {
	if cfg.CloseMarginBlocks < 1 || cfg.CloseMarginBlocks > 249_999_996 {
		return fmt.Errorf("channels.close_margin_blocks must be between 1 and 249999996")
	}
	minLock := 2*cfg.CloseMarginBlocks + 6
	if cfg.DefaultLockBlocks < minLock {
		return fmt.Errorf("channels.default_lock_blocks must be at least 2 * close_margin_blocks + 6 (%d)", minLock)
	}
	if cfg.MaxLockBlocks < cfg.DefaultLockBlocks {
		return fmt.Errorf("channels.max_lock_blocks must be at least channels.default_lock_blocks")
	}
	if cfg.MaxLockBlocks >= 500_000_000 {
		return fmt.Errorf("channels.max_lock_blocks must be below 500000000")
	}
	if cfg.MinFeeSatoshis < 1 || uint64(cfg.MinFeeSatoshis) >= 2_100_000_000_000_000 {
		return fmt.Errorf("channels.min_fee_sats must be between 1 and 2099999999999999")
	}
	if cfg.MinOutputSatoshis < 1 || uint64(cfg.MinOutputSatoshis) >= 2_100_000_000_000_000 {
		return fmt.Errorf("channels.min_output_sats must be between 1 and 2099999999999999")
	}
	if uint64(cfg.MinFeeSatoshis) > 2_100_000_000_000_000-uint64(cfg.MinOutputSatoshis) {
		return fmt.Errorf("channels.min_fee_sats plus channels.min_output_sats must not exceed 2100000000000000")
	}
	if cfg.MaxPendingPerPayer < 1 || cfg.MaxPendingPerPayer > cfg.MaxPending {
		return fmt.Errorf("channels.max_pending_per_payer must be between 1 and channels.max_pending")
	}
	if cfg.MaxPending < 1 || cfg.MaxPending > cfg.MaxChannels {
		return fmt.Errorf("channels.max_pending must be between 1 and channels.max_channels")
	}
	if cfg.MaxChannels < 1 {
		return fmt.Errorf("channels.max_channels must be at least 1")
	}
	if cfg.OpenExpirySeconds < 1 {
		return fmt.Errorf("channels.open_expiry_seconds must be at least 1")
	}
	if cfg.MaxBEEFBytes < 1 || cfg.MaxBEEFBytes > 16<<20 {
		return fmt.Errorf("channels.max_beef_bytes must be between 1 and 16777216")
	}
	if cfg.StaleTipMinutes < 1 || cfg.StaleTipMinutes > 10080 {
		return fmt.Errorf("channels.stale_tip_minutes must be between 1 and 10080")
	}
	if cfg.TerminalKeepBlocks < 1 || cfg.TerminalKeepBlocks > 10_000_000 {
		return fmt.Errorf("channels.terminal_keep_blocks must be between 1 and 10000000")
	}
	return nil
}

func undecodedChannelKeys(md toml.MetaData) []string {
	var keys []string
	for _, key := range md.Undecoded() {
		if len(key) > 0 && key[0] == "channels" {
			keys = append(keys, key.String())
		}
	}
	sort.Strings(keys)
	return keys
}
