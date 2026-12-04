package config

import "fmt"

type ChannelsConfig struct {
	Enabled           bool `toml:"enabled"`
	CloseMarginBlocks int  `toml:"close_margin_blocks"`
	DefaultLockBlocks int  `toml:"default_lock_blocks"`
	MaxLockBlocks     int  `toml:"max_lock_blocks"`
	MinFeeSatoshis    int  `toml:"min_fee_sats"`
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
	return nil
}
