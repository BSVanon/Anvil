package config

// SidecarConfig holds the node's own side-car event journal limits. A zero
// value takes the built-in default (finalizeSidecar fills it), which is what
// earlier releases used. All three keys apply after a restart.
type SidecarConfig struct {
	// EventsMax is the most events the journal keeps; the oldest go first.
	// Default 1000000, range 1000 to 100000000.
	EventsMax int `toml:"events_max"`
	// EventsRetentionDays is the longest an event is kept. Default 7, range
	// 1 to 90.
	EventsRetentionDays int `toml:"events_retention_days"`
	// EventsQueue is how many events wait for the journal writer before more
	// are dropped and counted. Default 10000, range 100 to 100000. The queue
	// is allocated whole at the first grant (24 bytes an event), so the bound
	// keeps it to about 2.4 MB.
	EventsQueue int `toml:"events_queue"`
}

// The defaults equal the journal's built-in limits (internal/sidecar
// DefaultEventLimits; a test in cmd/anvil keeps the two equal).
const (
	DefaultSidecarEventsMax          = 1000000
	DefaultSidecarEventsRetentionDay = 7
	DefaultSidecarEventsQueue        = 10000
)

func finalizeSidecar(s *SidecarConfig) error {
	for _, item := range []struct {
		key      string
		value    *int
		def, min int
		max      int
	}{
		{"sidecar.events_max", &s.EventsMax, DefaultSidecarEventsMax, 1000, 100000000},
		{"sidecar.events_retention_days", &s.EventsRetentionDays, DefaultSidecarEventsRetentionDay, 1, 90},
		{"sidecar.events_queue", &s.EventsQueue, DefaultSidecarEventsQueue, 100, 100000},
	} {
		if *item.value == 0 {
			*item.value = item.def
		}
		if err := validateInt(item.key, *item.value, item.min, item.max); err != nil {
			return err
		}
	}
	return nil
}
