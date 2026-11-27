package config

// DefaultBroadcasters returns the broadcaster list a node gets from an empty
// configuration file, so release publishing without a node TOML file uses
// exactly the node's defaults.
func DefaultBroadcasters() []BroadcasterConfig {
	cfg, err := Parse(nil)
	if err != nil {
		return nil
	}
	return append([]BroadcasterConfig(nil), cfg.ARC.Broadcasters...)
}
