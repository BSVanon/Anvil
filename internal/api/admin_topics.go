package api

import (
	"errors"
	"io"
	"net/http"

	"github.com/BSVanon/Anvil/internal/overlay/declared/operations"
	"github.com/BSVanon/Anvil/internal/overlay/health"
)

const maxAdminTopicDeclarationBody = 64 << 10

type adminTopicsResponse struct {
	Active          []operations.Entry   `json:"active"`
	BootRefused     []operations.Refusal `json:"boot_refused"`
	OnDisk          operations.State     `json:"on_disk"`
	RestartRequired bool                 `json:"restart_required"`
	// Storage is each loaded declared topic's stored outputs, BEEF bytes and
	// quota. It is operator-only and appears on no public route.
	Storage []health.TopicQuota `json:"storage,omitempty"`
}

type topicRefusalResponse struct {
	Code     string `json:"code"`
	Message  string `json:"message"`
	Location string `json:"location,omitempty"`
}

func (s *Server) adminTopics() adminTopicsResponse {
	onDisk := operations.List(s.admin.cfg.TopicDir, s.admin.cfg.TopicReserved)
	active := append(make([]operations.Entry, 0, len(s.admin.cfg.TopicBoot.Loaded)), s.admin.cfg.TopicBoot.Loaded...)
	if s.admin.cfg.TopicHealth != nil {
		suggested := make(map[string]struct{})
		_, abandoned, available := s.overlayAbandonmentSummary(true)
		for _, manager := range s.declaredReindexSuggestions(s.admin.cfg.TopicHealth.Snapshot().DeclaredReindexSuggested, abandoned) {
			suggested[manager] = struct{}{}
		}
		for i := range active {
			_, live := suggested[active[i].Manager]
			active[i].ReindexSuggested = live || (!available && active[i].ReindexSuggested)
		}
	}
	for i := range active {
		active[i].IndexCompletionPending = s.overlayCompletionCount(active[i].Manager)
	}
	bootRefused := append(make([]operations.Refusal, 0, len(s.admin.cfg.TopicBoot.Refused)), s.admin.cfg.TopicBoot.Refused...)
	restartRequired := s.admin.cfg.TopicsEnabled && !sameTopicState(s.admin.cfg.TopicBoot, onDisk)
	quotas, _ := s.admin.cfg.TopicHealth.DeclaredQuotas()
	return adminTopicsResponse{Active: active, BootRefused: bootRefused, OnDisk: onDisk, RestartRequired: restartRequired, Storage: quotas}
}

func sameTopicState(boot, disk operations.State) bool {
	if len(boot.Loaded) != len(disk.Loaded) || len(boot.Refused) != len(disk.Refused) {
		return false
	}
	for i := range boot.Loaded {
		if boot.Loaded[i].File != disk.Loaded[i].File || boot.Loaded[i].Manager != disk.Loaded[i].Manager ||
			boot.Loaded[i].Service != disk.Loaded[i].Service || boot.Loaded[i].Fingerprint != disk.Loaded[i].Fingerprint {
			return false
		}
	}
	for i := range boot.Refused {
		if boot.Refused[i].File != disk.Refused[i].File || boot.Refused[i].Fingerprint != disk.Refused[i].Fingerprint ||
			boot.Refused[i].Code != disk.Refused[i].Code || boot.Refused[i].Location != disk.Refused[i].Location {
			return false
		}
	}
	return true
}

func (s *Server) handleAdminTopics(w http.ResponseWriter, _ *http.Request) {
	if s.admin.cfg.TopicDir == "" {
		writeError(w, http.StatusServiceUnavailable, "topics unavailable")
		return
	}
	writeJSON(w, http.StatusOK, s.adminTopics())
}

func (s *Server) handleAdminTopicsPut(w http.ResponseWriter, r *http.Request) {
	if s.admin.cfg.TopicDir == "" {
		writeError(w, http.StatusServiceUnavailable, "topics unavailable")
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxAdminTopicDeclarationBody))
	if err != nil {
		writeError(w, http.StatusRequestEntityTooLarge, "declaration exceeds a limit")
		return
	}
	declaration, _, err := operations.Check(body, s.admin.cfg.TopicDir, s.admin.cfg.TopicReserved)
	if err != nil {
		writeTopicRefusal(w, err)
		return
	}
	if declaration.Manager != r.PathValue("manager") {
		writeError(w, http.StatusBadRequest, "manager does not match declaration")
		return
	}
	if !s.lockAdminMutation(w, r) {
		return
	}
	_, fingerprint, err := operations.Add(body, s.admin.cfg.TopicDir, s.admin.cfg.TopicReserved)
	restartRequired := false
	if err == nil {
		restartRequired = s.adminTopics().RestartRequired
	}
	s.admin.adminMu.Unlock()
	if err != nil {
		writeTopicRefusal(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"fingerprint": fingerprint, "restart_required": restartRequired})
}

func (s *Server) handleAdminTopicsDelete(w http.ResponseWriter, r *http.Request) {
	if s.admin.cfg.TopicDir == "" {
		writeError(w, http.StatusServiceUnavailable, "topics unavailable")
		return
	}
	if err := drainAdminBody(w, r); err != nil {
		writeError(w, http.StatusBadRequest, "invalid declaration request")
		return
	}
	if !s.lockAdminMutation(w, r) {
		return
	}
	err := operations.Remove(r.PathValue("manager"), s.admin.cfg.TopicDir)
	restartRequired := false
	if err == nil {
		restartRequired = s.adminTopics().RestartRequired
	}
	s.admin.adminMu.Unlock()
	if err != nil {
		writeTopicRefusal(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"restart_required": restartRequired})
}

func writeTopicRefusal(w http.ResponseWriter, err error) {
	var refusal *operations.RefusalError
	if errors.As(err, &refusal) {
		writeJSON(w, http.StatusBadRequest, topicRefusalResponse{Code: refusal.Code, Message: refusal.Message, Location: refusal.Location})
		return
	}
	writeError(w, http.StatusServiceUnavailable, "topics unavailable")
}
