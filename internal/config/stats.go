package config

// StatsConfig sets what the node's public /stats route shows about its own
// traffic.
type StatsConfig struct {
	// PublicTraffic adds a traffic block (family totals, and the last 24
	// completed hours) to public /stats. It is shown only while the node
	// is also open and listed; a closed or unlisted node never shows it.
	// Default true.
	PublicTraffic bool `toml:"public_traffic"`
}
