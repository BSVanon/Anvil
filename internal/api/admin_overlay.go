package api

import (
	"os"
	"time"
)

type adminOverlayState struct {
	exists bool
	size   int64
	mtime  time.Time
}

func statAdminOverlay(path string) (adminOverlayState, error) {
	info, err := os.Stat(path)
	if os.IsNotExist(err) {
		return adminOverlayState{}, nil
	}
	if err != nil {
		return adminOverlayState{}, err
	}
	return adminOverlayState{exists: true, size: info.Size(), mtime: info.ModTime()}, nil
}

// PollAdminOperatorKeys performs the daemon's five-second overlay check. The
// common path only stats the file; parsing and snapshot publication happen
// only after mtime or size changes. A bad generation never replaces the last
// good authorization snapshot.
func (s *Server) PollAdminOperatorKeys() {
	a := s.admin
	if a.cfg.Settings == nil || a.cfg.SettingsOverlayFile == "" {
		return
	}
	observed, err := statAdminOverlay(a.cfg.SettingsOverlayFile)
	if err != nil {
		a.setOverlayWarning("settings: cannot inspect settings.toml; live operator keys unchanged")
		return
	}

	a.adminMu.Lock()
	if a.overlayKnown && observed == a.overlayState && !a.hasOverlayWarning() {
		a.adminMu.Unlock()
		return
	}
	// Restat after taking adminMu so a concurrent API patch cannot let an
	// older parsed generation publish after its new key snapshot.
	observed, err = statAdminOverlay(a.cfg.SettingsOverlayFile)
	if err != nil {
		a.adminMu.Unlock()
		a.setOverlayWarning("settings: cannot inspect settings.toml; live operator keys unchanged")
		return
	}
	if a.overlayKnown && observed == a.overlayState && !a.hasOverlayWarning() {
		a.adminMu.Unlock()
		return
	}
	a.overlayState = observed
	a.overlayKnown = true
	entry, err := a.cfg.Settings.Get("api.operator_keys")
	if err != nil {
		a.setOverlayWarning("settings: ignored invalid settings.toml; live operator keys unchanged")
		a.adminMu.Unlock()
		return
	}
	keys, ok := jsonStringSlice(entry.Value)
	if !ok {
		a.setOverlayWarning("settings: ignored invalid operator keys; live operator keys unchanged")
		a.adminMu.Unlock()
		return
	}
	a.replaceOperatorKeys(keys)
	a.clearOverlayWarning()
	a.adminMu.Unlock()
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

func (a *adminState) setOverlayWarning(warning string) {
	a.warningsMu.Lock()
	a.overlayWarning = warning
	a.warningsMu.Unlock()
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
