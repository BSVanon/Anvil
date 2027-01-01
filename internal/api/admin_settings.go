package api

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"sort"
	"strings"

	"github.com/BSVanon/Anvil/internal/config"
	"github.com/BSVanon/Anvil/internal/config/settings"
	"github.com/BSVanon/Anvil/internal/storage"
)

const maxAdminJSONBody = 1 << 20

var errOperatorKeysEmpty = errors.New("api.operator_keys cannot be empty")

func (s *Server) handleAdminSettings(w http.ResponseWriter, _ *http.Request) {
	if s.admin.cfg.Settings == nil {
		writeError(w, http.StatusServiceUnavailable, "settings unavailable")
		return
	}
	entries, err := s.admin.cfg.Settings.Show()
	if err != nil {
		writeError(w, http.StatusInternalServerError, "settings unavailable")
		return
	}
	writeJSON(w, http.StatusOK, entries)
}

type adminSettingsPatch struct {
	Set   map[string]json.RawMessage `json:"set"`
	Unset []string                   `json:"unset"`
}

func (s *Server) handleAdminSettingsPatch(w http.ResponseWriter, r *http.Request) {
	store := s.admin.cfg.Settings
	if store == nil {
		writeError(w, http.StatusServiceUnavailable, "settings unavailable")
		return
	}
	var patch adminSettingsPatch
	if err := decodeAdminJSON(w, r, &patch); err != nil {
		writeAdminDecodeError(w, err, "invalid settings patch")
		return
	}
	keys := make([]string, 0, len(patch.Set))
	var replacementKeys []string
	for key := range patch.Set {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	assignments := make([]settings.Assignment, 0, len(keys))
	for _, key := range keys {
		if settings.IsRootOnly(key) {
			writeError(w, http.StatusBadRequest, "root-only setting")
			return
		}
		value, err := decodeJSONValue(patch.Set[key])
		if err != nil {
			writeSettingsValueRefusal(w, key, "invalid settings value")
			return
		}
		if key == "ops.alert_label" && !config.AlertLabelInputValid(value) {
			writeError(w, http.StatusBadRequest, "settings change refused: "+key)
			return
		}
		if key == "api.operator_keys" {
			values, ok := jsonStringSlice(value)
			if !ok || len(values) == 0 {
				writeError(w, http.StatusBadRequest, "api.operator_keys cannot be empty; use the CLI to clear it")
				return
			}
			replacementKeys = values
		}
		literal, err := settings.TOMLLiteral(value)
		if err != nil {
			writeSettingsValueRefusal(w, key, "invalid settings value")
			return
		}
		assignment, err := settings.ParseAssignment(config.Config{}, key+"="+literal)
		if err != nil || assignment.Key != strings.TrimSpace(key) {
			writeSettingsValueRefusal(w, key, "settings change refused")
			return
		}
		assignments = append(assignments, assignment)
	}
	for _, key := range patch.Unset {
		if settings.IsRootOnly(key) {
			writeError(w, http.StatusBadRequest, "root-only setting")
			return
		}
		if key == "api.operator_keys" {
			replacementKeys = []string{}
		}
	}
	var check func(any) error
	var effectiveKeys []string
	if replacementKeys != nil {
		check = func(value any) error {
			cfg, ok := value.(*config.Config)
			if !ok || len(cfg.API.OperatorKeys) == 0 {
				return errOperatorKeysEmpty
			}
			effectiveKeys = append([]string{}, cfg.API.OperatorKeys...)
			return nil
		}
	}
	if !s.lockAdminMutation(w, r) {
		return
	}
	answers, err := store.PatchChecked(assignments, patch.Unset, check)
	if err != nil {
		s.admin.adminMu.Unlock()
		if errors.Is(err, errOperatorKeysEmpty) {
			writeError(w, http.StatusBadRequest, "api.operator_keys cannot be empty; use the CLI to clear it")
		} else if errors.Is(err, config.ErrSettingsRestartHour) {
			writeError(w, http.StatusBadRequest, restartHourRefusal)
		} else if errors.Is(err, storage.ErrCapOverDisk) {
			writeError(w, http.StatusBadRequest, "settings change refused ("+strings.Join(keys, ", ")+"): "+storage.RefusalCapOverDisk)
		} else {
			writeError(w, http.StatusBadRequest, "settings change refused: "+strings.Join(keys, ", "))
		}
		return
	}
	if replacementKeys != nil {
		s.admin.replaceOperatorKeys(effectiveKeys)
	}
	for _, answer := range answers {
		if answer.Key == "storage.draining" {
			entry, err := store.Get("storage.draining")
			draining, ok := entry.Value.(bool)
			if err != nil || !ok {
				s.admin.adminMu.Unlock()
				writeError(w, http.StatusInternalServerError, "settings unavailable")
				return
			}
			s.setStorageDraining(draining)
			break
		}
	}
	if !s.applyRestartHourAnswers(store, answers) {
		s.admin.adminMu.Unlock()
		writeError(w, http.StatusInternalServerError, "settings unavailable")
		return
	}
	s.admin.adminMu.Unlock()
	writeJSON(w, http.StatusOK, answers)
}

func decodeAdminJSON(w http.ResponseWriter, r *http.Request, dst any) error {
	return decodeAdminJSONLimit(w, r, dst, maxAdminJSONBody)
}

func decodeAdminJSONLimit(w http.ResponseWriter, r *http.Request, dst any, limit int64) error {
	r.Body = http.MaxBytesReader(w, r.Body, limit)
	decoder := json.NewDecoder(r.Body)
	decoder.UseNumber()
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(dst); err != nil {
		return err
	}
	if err := decoder.Decode(&struct{}{}); err != io.EOF {
		return fmt.Errorf("trailing JSON")
	}
	return nil
}

func drainAdminBody(w http.ResponseWriter, r *http.Request) error {
	r.Body = http.MaxBytesReader(w, r.Body, maxAdminJSONBody)
	_, err := io.Copy(io.Discard, r.Body)
	return err
}

func writeAdminDecodeError(w http.ResponseWriter, err error, message string) {
	var tooLarge *http.MaxBytesError
	if errors.As(err, &tooLarge) {
		writeError(w, http.StatusRequestEntityTooLarge, "request body too large")
		return
	}
	writeError(w, http.StatusBadRequest, message)
}

func writeSettingsValueRefusal(w http.ResponseWriter, key, fallback string) {
	if slices.ContainsFunc(settings.KnownKeys(config.Config{}), func(known settings.Key) bool {
		return known.Name == key && !known.RootOnly
	}) {
		writeError(w, http.StatusBadRequest, "settings change refused: "+key)
		return
	}
	writeError(w, http.StatusBadRequest, fallback)
}

func decodeJSONValue(raw json.RawMessage) (any, error) {
	decoder := json.NewDecoder(strings.NewReader(string(raw)))
	decoder.UseNumber()
	var value any
	err := decoder.Decode(&value)
	return value, err
}

func jsonStringSlice(value any) ([]string, bool) {
	values, ok := value.([]any)
	if !ok {
		return nil, false
	}
	out := make([]string, len(values))
	for i, value := range values {
		text, ok := value.(string)
		if !ok {
			return nil, false
		}
		out[i] = text
	}
	return out, true
}
