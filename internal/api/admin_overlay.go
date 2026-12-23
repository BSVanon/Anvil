package api

import (
	"crypto/sha256"
	"errors"
	"io"
	"log/slog"
	"os"
)

const maxAdminOverlayBytes int64 = 1 << 20

var errAdminOverlayTooLarge = errors.New("settings overlay is too large")

type adminOverlayState struct {
	exists bool
	hash   [sha256.Size]byte
}

// readAdminOverlayState identifies a generation by its bytes, not filesystem
// metadata: a CLI may replace an equal-size file inside a coarse mtime tick.
func readAdminOverlayState(path string) (adminOverlayState, error) {
	file, err := os.Open(path)
	if os.IsNotExist(err) {
		return adminOverlayState{}, nil
	}
	if err != nil {
		return adminOverlayState{}, err
	}
	defer file.Close()
	data, err := io.ReadAll(io.LimitReader(file, maxAdminOverlayBytes+1))
	if err != nil {
		return adminOverlayState{}, err
	}
	if int64(len(data)) > maxAdminOverlayBytes {
		return adminOverlayState{}, errAdminOverlayTooLarge
	}
	return adminOverlayState{exists: true, hash: sha256.Sum256(data)}, nil
}

// PollAdminOperatorKeys performs the daemon's five-second overlay check. The
// common path hashes the bounded file; parsing and snapshot publication happen
// only after content changes. A bad generation never replaces the last good
// authorization snapshot.
func (s *Server) PollAdminOperatorKeys() {
	a := s.admin
	if a.cfg.Settings == nil || a.cfg.SettingsOverlayFile == "" {
		return
	}
	observed, err := readAdminOverlayState(a.cfg.SettingsOverlayFile)
	if err != nil {
		s.noteAdminOverlayReadWarning(err)
		return
	}

	a.adminMu.Lock()
	if a.overlayKnown && observed == a.overlayState && !a.hasOverlayWarning() {
		a.adminMu.Unlock()
		return
	}
	// Re-read after taking adminMu so a concurrent API patch cannot let an
	// older parsed generation publish after its new key snapshot.
	observed, err = readAdminOverlayState(a.cfg.SettingsOverlayFile)
	if err != nil {
		a.adminMu.Unlock()
		s.noteAdminOverlayReadWarning(err)
		return
	}
	if a.overlayKnown && observed == a.overlayState && !a.hasOverlayWarning() {
		a.adminMu.Unlock()
		return
	}
	a.overlayState = observed
	a.overlayKnown = true
	entries, err := a.cfg.Settings.Show()
	if err != nil {
		a.setOverlayWarning("settings: ignored invalid settings.toml; live operator keys unchanged")
		a.adminMu.Unlock()
		return
	}
	values := make(map[string]any, 3)
	for _, entry := range entries {
		if entry.Key == "api.operator_keys" || entry.Key == "storage.draining" || entry.Key == restartHourKey {
			values[entry.Key] = entry.Value
		}
	}
	keys, ok := jsonStringSlice(values["api.operator_keys"])
	if !ok {
		a.setOverlayWarning("settings: ignored invalid operator keys; live operator keys unchanged")
		a.adminMu.Unlock()
		return
	}
	draining, ok := values["storage.draining"].(bool)
	if !ok {
		a.setOverlayWarning("settings: ignored invalid storage draining setting; live storage draining unchanged")
		a.adminMu.Unlock()
		return
	}
	restartHour, ok := restartHourValue(values[restartHourKey])
	if !ok {
		a.setOverlayWarning("settings: ignored invalid settings restart hour; live settings restart hour unchanged")
		a.adminMu.Unlock()
		return
	}
	a.replaceOperatorKeys(keys)
	s.setStorageDraining(draining)
	a.selfRestart.setHour(restartHour)
	a.clearOverlayWarning()
	a.adminMu.Unlock()
}

func (s *Server) noteAdminOverlayReadWarning(err error) {
	warning := "settings: cannot inspect settings.toml; live operator keys unchanged"
	if errors.Is(err, errAdminOverlayTooLarge) {
		warning = "settings: settings.toml is too large; live operator keys unchanged"
	}
	if !s.admin.setOverlayWarning(warning) {
		return
	}
	logger := s.logger
	if logger == nil {
		logger = slog.Default()
	}
	logger.Warn("operator key overlay reload refused", "reason", warning)
}

func (a *adminState) recordWarning(warning string) {
	a.warningsMu.Lock()
	defer a.warningsMu.Unlock()
	for _, existing := range a.runtimeWarnings {
		if existing == warning {
			return
		}
	}
	a.runtimeWarnings = append(a.runtimeWarnings, warning)
}

func (a *adminState) setOverlayWarning(warning string) bool {
	a.warningsMu.Lock()
	changed := a.overlayWarning != warning
	a.overlayWarning = warning
	a.warningsMu.Unlock()
	return changed
}

func (a *adminState) clearOverlayWarning() {
	a.warningsMu.Lock()
	a.overlayWarning = ""
	a.warningsMu.Unlock()
}

func (a *adminState) hasOverlayWarning() bool {
	a.warningsMu.RLock()
	defer a.warningsMu.RUnlock()
	return a.overlayWarning != ""
}

func (a *adminState) recordedConfigWarnings() []string {
	return append([]string{}, a.configWarnings...)
}

func (a *adminState) recordedRuntimeWarnings() []string {
	a.warningsMu.RLock()
	defer a.warningsMu.RUnlock()
	warnings := append([]string{}, a.runtimeWarnings...)
	if a.overlayWarning != "" {
		warnings = append(warnings, a.overlayWarning)
	}
	return warnings
}

func (a *adminState) recordedWarnings() []string {
	warnings := a.recordedConfigWarnings()
	return append(warnings, a.recordedRuntimeWarnings()...)
}
