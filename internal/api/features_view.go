package api

import (
	"fmt"

	"github.com/BSVanon/Anvil/internal/config"
	"github.com/BSVanon/Anvil/internal/config/settings"
)

// Where a feature's controlling value was set.
const (
	FeatureSourceDefault  = "default"
	FeatureSourceConfig   = "config_file"
	FeatureSourceOverride = "runtime_override"
)

// FeatureLine is one row of the features view: what the feature is, whether it
// is on, the key that controls it, and where that key's value came from.
type FeatureLine struct {
	Name           string `json:"name"`
	Summary        string `json:"summary"`
	On             bool   `json:"on"`
	Key            string `json:"key"`
	Source         string `json:"source"`
	Public         bool   `json:"public"`
	PendingRestart bool   `json:"pending_restart,omitempty"`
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
		if def.Name == "closed_mesh" {
			env.describeSavedMeshClosure(&line)
		}
		lines = append(lines, line)
	}
	return lines
}

func (s *Server) runtimeMeshClosure() (closed, explicit bool) {
	if s.gossipMgr != nil {
		return s.gossipMgr.MeshClosure()
	}
	startup := s.admin.cfg.Doctor
	return config.EffectiveMeshClosed(startup.MeshClosed, startup.AllowedPeerCount), startup.MeshClosed
}

func (e *FeatureEnv) describeSavedMeshClosure(line *FeatureLine) {
	flag, members := e.Settings["mesh.closed"], e.Settings["mesh.allowed_peers"]
	closed := e.Bool(flag.Key)
	peers, _ := jsonStringSlice(members.Value)
	savedClosed := config.EffectiveMeshClosed(closed, len(peers))
	saved := members
	if closed {
		saved = flag
	}
	_, runningExplicit := e.Srv.runtimeMeshClosure()
	line.Key = "mesh.allowed_peers"
	if runningExplicit {
		line.Key = "mesh.closed"
	}
	startupSource := e.Srv.admin.cfg.MeshClosureSource
	if startupSource == "" {
		startupSource = e.Srv.admin.startupMeshSources[line.Key]
	}
	line.Source = featureSource(startupSource)
	line.PendingRestart = line.On != savedClosed || line.Key != saved.Key || line.Source != featureSource(saved.Source)
	if line.PendingRestart {
		line.Summary += fmt.Sprintf(" (pending restart: %s from %s)", saved.Key, saved.Source)
	}
}
