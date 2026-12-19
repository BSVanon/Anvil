package api

import (
	"encoding/hex"
	"errors"
	"net/http"
	"net/url"
	"strings"

	"github.com/BSVanon/Anvil/internal/config"
	"github.com/BSVanon/Anvil/internal/config/settings"
)

var adminPeerKeys = []string{
	"mesh.seeds", "mesh.allowed_peers", "overlay.named_peers", "bsv.header_fallback_peers",
}

type adminPeersResponse struct {
	Mode string `json:"mode"`
	config.PeerRoster
	Applies settings.ApplyMode `json:"applies"`
}

func (s *Server) readAdminPeers() (adminPeersResponse, error) {
	response := adminPeersResponse{Mode: s.admin.cfg.Mode, Applies: settings.AppliesRestart}
	if s.admin.cfg.Settings == nil {
		return response, errAdminUnavailable
	}
	roster, err := config.ReadPeerRoster(s.admin.cfg.Settings)
	response.PeerRoster = roster
	return response, err
}

func (s *Server) handleAdminPeers(w http.ResponseWriter, _ *http.Request) {
	peers, err := s.readAdminPeers()
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, "peer settings unavailable")
		return
	}
	writeJSON(w, http.StatusOK, peers)
}

type adminPeerChange struct {
	PubKey     string `json:"pubkey"`
	MeshURL    string `json:"mesh_url"`
	OverlayURL string `json:"overlay_url"`
}

func (s *Server) handleAdminPeersAdd(w http.ResponseWriter, r *http.Request) {
	var change adminPeerChange
	if err := decodeAdminJSON(w, r, &change); err != nil {
		writeAdminDecodeError(w, err, "invalid peer")
		return
	}
	pubkey, meshURL, overlayURL, ok := validateAdminPeer(change)
	if !ok {
		writeError(w, http.StatusBadRequest, "invalid peer")
		return
	}
	if !s.lockAdminMutation(w, r) {
		return
	}
	peers, err := s.readAdminPeers()
	if err != nil {
		s.admin.adminMu.Unlock()
		writeError(w, http.StatusServiceUnavailable, "peer settings unavailable")
		return
	}
	index := -1
	for i, existing := range peers.AllowedPeers {
		if strings.EqualFold(existing, pubkey) {
			index = i
			break
		}
	}
	if index < 0 {
		peers.AllowedPeers = append(peers.AllowedPeers, pubkey)
		peers.Seeds = append(peers.Seeds, meshURL)
		peers.NamedPeers = append(peers.NamedPeers, overlayURL)
		peers.HeaderFallbackPeers = append(peers.HeaderFallbackPeers, overlayURL)
	} else {
		if index >= len(peers.Seeds) || index >= len(peers.NamedPeers) || index >= len(peers.HeaderFallbackPeers) {
			s.admin.adminMu.Unlock()
			writeError(w, http.StatusConflict, "peer arrays are not aligned; use anvil config to repair them")
			return
		}
		peers.AllowedPeers[index], peers.Seeds[index] = pubkey, meshURL
		peers.NamedPeers[index], peers.HeaderFallbackPeers[index] = overlayURL, overlayURL
	}
	if err := s.writeAdminPeers(peers, r); err != nil {
		s.admin.adminMu.Unlock()
		writeError(w, http.StatusBadRequest, "peer change refused")
		return
	}
	s.admin.adminMu.Unlock()
	writeJSON(w, http.StatusOK, peers)
}

func (s *Server) handleAdminPeersRemove(w http.ResponseWriter, r *http.Request) {
	identity := r.PathValue("identity")
	if identity == "" {
		var change struct {
			PubKey string `json:"pubkey"`
		}
		if err := decodeAdminJSON(w, r, &change); err != nil {
			writeAdminDecodeError(w, err, "invalid peer")
			return
		}
		identity = change.PubKey
	} else if err := drainAdminBody(w, r); err != nil {
		writeAdminDecodeError(w, err, "invalid peer")
		return
	}
	identity, _, _, ok := validateAdminPeer(adminPeerChange{PubKey: identity, MeshURL: "ws://localhost", OverlayURL: "http://localhost"})
	if !ok {
		writeError(w, http.StatusBadRequest, "invalid peer")
		return
	}
	if !s.lockAdminMutation(w, r) {
		return
	}
	peers, err := s.readAdminPeers()
	if err != nil {
		s.admin.adminMu.Unlock()
		writeError(w, http.StatusServiceUnavailable, "peer settings unavailable")
		return
	}
	index := -1
	for i, existing := range peers.AllowedPeers {
		if strings.EqualFold(existing, identity) {
			index = i
			break
		}
	}
	if index < 0 {
		s.admin.adminMu.Unlock()
		writeError(w, http.StatusNotFound, "peer not configured")
		return
	}
	if index >= len(peers.Seeds) || index >= len(peers.NamedPeers) || index >= len(peers.HeaderFallbackPeers) {
		s.admin.adminMu.Unlock()
		writeError(w, http.StatusConflict, "peer arrays are not aligned; use anvil config to repair them")
		return
	}
	peers.AllowedPeers = removeStringAt(peers.AllowedPeers, index)
	peers.Seeds = removeStringAt(peers.Seeds, index)
	peers.NamedPeers = removeStringAt(peers.NamedPeers, index)
	peers.HeaderFallbackPeers = removeStringAt(peers.HeaderFallbackPeers, index)
	if err := s.writeAdminPeers(peers, r); err != nil {
		s.admin.adminMu.Unlock()
		writeError(w, http.StatusBadRequest, "peer change refused")
		return
	}
	s.admin.adminMu.Unlock()
	writeJSON(w, http.StatusOK, peers)
}

func (s *Server) writeAdminPeers(peers adminPeersResponse, r *http.Request) error {
	values := [][]string{peers.Seeds, peers.AllowedPeers, peers.NamedPeers, peers.HeaderFallbackPeers}
	assignments := make([]settings.Assignment, 0, len(adminPeerKeys))
	for i, key := range adminPeerKeys {
		literal, err := settings.TOMLLiteral(values[i])
		if err != nil {
			return err
		}
		assignment, err := settings.ParseAssignment(config.Config{}, key+"="+literal)
		if err != nil {
			return err
		}
		assignments = append(assignments, assignment)
	}
	var check func(any) error
	// Only removing the last allowed peer can produce an empty roster here.
	// Check the merged configuration under the settings lock, since mesh.closed
	// may have changed since startup or since the roster was read.
	if hasScopedCall(r) && len(peers.AllowedPeers) == 0 {
		check = func(value any) error {
			cfg, ok := value.(*config.Config)
			if !ok || !cfg.Mesh.EffectiveClosed() {
				return errors.New("scoped peer change would open the mesh")
			}
			return nil
		}
	}
	_, err := s.admin.cfg.Settings.PatchChecked(assignments, nil, check)
	return err
}

func validateAdminPeer(change adminPeerChange) (string, string, string, bool) {
	pubkey := strings.ToLower(strings.TrimSpace(change.PubKey))
	decoded, err := hex.DecodeString(pubkey)
	if err != nil || len(decoded) != 33 || (decoded[0] != 2 && decoded[0] != 3) {
		return "", "", "", false
	}
	meshURL := strings.TrimSpace(change.MeshURL)
	parsed, err := url.Parse(meshURL)
	if err != nil || parsed.Host == "" || (parsed.Scheme != "ws" && parsed.Scheme != "wss") {
		return "", "", "", false
	}
	overlayURL := strings.TrimSpace(change.OverlayURL)
	valid, rejected := config.FilterTrustedHeaderPeers([]string{overlayURL})
	if len(valid) != 1 || len(rejected) != 0 {
		return "", "", "", false
	}
	return pubkey, meshURL, overlayURL, true
}

func removeStringAt(values []string, index int) []string {
	return append(values[:index:index], values[index+1:]...)
}

var errAdminUnavailable = &adminUnavailableError{}

type adminUnavailableError struct{}

func (*adminUnavailableError) Error() string { return "admin provider unavailable" }
