package config

import "github.com/BSVanon/Anvil/internal/config/settings"

// PeerRoster holds the four configured peer lists used by gateway peer management.
type PeerRoster struct {
	Seeds               []string `json:"seeds"`
	AllowedPeers        []string `json:"allowed_peers"`
	NamedPeers          []string `json:"named_peers"`
	HeaderFallbackPeers []string `json:"header_fallback_peers"`
}

// ReadPeerRoster reads saved base and overlay lists before runtime defaults
// and filtering, honoring the explicitly configured legacy seed alias.
func ReadPeerRoster(store *settings.Store) (PeerRoster, error) {
	var configured Config
	if err := store.ReadConfigured(&configured); err != nil {
		return PeerRoster{}, err
	}
	return PeerRoster{
		Seeds:               append([]string{}, configuredMeshSeeds(configured.Mesh.Seeds, configured.LegacyMesh.Seeds)...),
		AllowedPeers:        append([]string{}, configured.Mesh.AllowedPeers...),
		NamedPeers:          append([]string{}, configured.Overlay.NamedPeers...),
		HeaderFallbackPeers: append([]string{}, configured.BSV.HeaderFallbackPeers...),
	}, nil
}
