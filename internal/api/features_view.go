package api

import "github.com/BSVanon/Anvil/internal/config/settings"

// Where a feature's controlling value was set.
const (
	FeatureSourceDefault  = "default"
	FeatureSourceConfig   = "config_file"
	FeatureSourceOverride = "runtime_override"
)

// FeatureLine is one row of the features view: what the feature is, whether it
// is on, the key that controls it, and where that key's value came from.
type FeatureLine struct {
	Name    string `json:"name"`
	Summary string `json:"summary"`
	On      bool   `json:"on"`
	Key     string `json:"key"`
	Source  string `json:"source"`
	Public  bool   `json:"public"`
}

// featureSource names the layer that supplied an effective value.
func featureSource(source settings.Source) string {
	switch source {
	case settings.SourceBase:
		return FeatureSourceConfig
	case settings.SourceOverlay:
		return FeatureSourceOverride
	}
	return FeatureSourceDefault
}

// features builds the operator's on/off view from the service registry, so a
// registered service cannot be missing from it. Operator route only.
func (s *Server) features() []FeatureLine {
	env := &FeatureEnv{Srv: s}
	if s.admin != nil && s.admin.cfg.Settings != nil {
		if entries, err := s.admin.cfg.Settings.Show(); err == nil {
			env.Settings = make(map[string]settings.Entry, len(entries))
			for _, entry := range entries {
				env.Settings[entry.Key] = entry
			}
		}
	}
	lines := []FeatureLine{}
	for _, def := range registeredServices() {
		if def.Available != nil && !def.Available(env) {
			continue
		}
		line := FeatureLine{Name: def.Name, Summary: def.Summary, On: def.On(env), Key: def.Key, Public: def.Public}
		if entry, ok := env.Settings[def.Key]; ok {
			line.Source = featureSource(entry.Source)
		}
		lines = append(lines, line)
	}
	return lines
}
