package config

import (
	"fmt"
	"unicode/utf8"
)

// CapboxConfig is the [capbox] table: capability boxes (queues) an owner
// creates on this node and anyone holding a box's secret can send to.
type CapboxConfig struct {
	// Enabled serves the queue routes (/q/{id} and the owner routes).
	// Default true. Off, they answer ERR_QUEUES_DISABLED.
	Enabled bool `toml:"enabled"`
	// RotationGraceSeconds keeps a replaced secret valid this long after a
	// rotation. Default 600; 0 selects the default; at most 7 days.
	RotationGraceSeconds int `toml:"rotation_grace_seconds"`
	// MaxBoxesPerOwner bounds the boxes one owner holds, revoked or expired
	// ones still holding messages included. Default 32.
	MaxBoxesPerOwner int `toml:"max_boxes_per_owner"`
	// OwnerMaxBytes bounds the body bytes all of one owner's queues hold.
	// Default 64 MiB.
	OwnerMaxBytes int64 `toml:"owner_max_bytes"`
	// BoxRatePerMinute is the default and the ceiling of a queue's send
	// rate. Default 60.
	BoxRatePerMinute int `toml:"box_rate_per_minute"`
	// BoxMaxMessages is the default and the ceiling of a queue's stored
	// messages. Default 1000.
	BoxMaxMessages int `toml:"box_max_messages"`
	// BoxMaxBytes is the default and the ceiling of a queue's stored body
	// bytes. Default 16 MiB.
	BoxMaxBytes int64 `toml:"box_max_bytes"`
	// DefaultMessageBox is the message box a queue delivers to unless its
	// owner picks another. Default "queue".
	DefaultMessageBox string `toml:"default_message_box"`
}

func defaultCapboxConfig() CapboxConfig {
	return CapboxConfig{
		Enabled: true, RotationGraceSeconds: 600, MaxBoxesPerOwner: 32, OwnerMaxBytes: 64 << 20,
		BoxRatePerMinute: 60, BoxMaxMessages: 1000, BoxMaxBytes: 16 << 20, DefaultMessageBox: "queue",
	}
}

func finalizeCapbox(c *CapboxConfig) error {
	d := defaultCapboxConfig()
	if c.RotationGraceSeconds == 0 {
		c.RotationGraceSeconds = d.RotationGraceSeconds
	}
	if c.DefaultMessageBox == "" {
		c.DefaultMessageBox = d.DefaultMessageBox
	}
	checks := []struct {
		key      string
		value    int64
		min, max int64
	}{
		{"rotation_grace_seconds", int64(c.RotationGraceSeconds), 1, 7 * 24 * 3600},
		{"max_boxes_per_owner", int64(c.MaxBoxesPerOwner), 1, 10000},
		{"owner_max_bytes", c.OwnerMaxBytes, 1 << 20, 1 << 40},
		{"box_rate_per_minute", int64(c.BoxRatePerMinute), 1, 6000},
		{"box_max_messages", int64(c.BoxMaxMessages), 1, 1000000},
		{"box_max_bytes", c.BoxMaxBytes, 1 << 20, 1 << 40},
	}
	for _, check := range checks {
		if check.value < check.min || check.value > check.max {
			return fmt.Errorf("capbox.%s must be from %d through %d, got %d", check.key, check.min, check.max, check.value)
		}
	}
	box := c.DefaultMessageBox
	if len(box) > 128 || !utf8.ValidString(box) {
		return fmt.Errorf("capbox.default_message_box must be valid UTF-8 of at most 128 bytes")
	}
	for i := 0; i < len(box); i++ {
		if box[i] < 0x20 || box[i] == 0x7f {
			return fmt.Errorf("capbox.default_message_box must not contain control characters")
		}
	}
	return nil
}
