package api

import (
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/BSVanon/Anvil/internal/doctor"
	"github.com/BSVanon/Anvil/internal/sitewatch"
)

// AdminWatch is the runtime's operator-only view and acknowledgement writer.
type AdminWatch interface {
	StatusSnapshot() ([]sitewatch.Version, time.Time, bool)
	Ack(name, outpoint string) (sitewatch.AckResult, error)
}

// The signed transport has a separate ceiling before it can authenticate a
// request. Apply this two-field limit inside the operator gate.
const maxWatchAckBody = 4 << 10

type adminWatchSite struct {
	Name     string                 `json:"name"`
	Origin   string                 `json:"origin"`
	Latest   string                 `json:"latest"`
	Seq      int                    `json:"seq"`
	Acked    string                 `json:"acked"`
	Unacked  []string               `json:"unacked"`
	Epoch    uint64                 `json:"epoch"`
	State    sitewatch.VersionState `json:"state"`
	Code     doctor.Code            `json:"code"`
	LastPass *time.Time             `json:"last_pass"`
	Complete bool                   `json:"complete"`
	Gateways []struct{}             `json:"gateways"`
}

func (s *Server) adminWatch() AdminWatch {
	if watch := s.admin.cfg.Watch; watch != nil {
		return watch()
	}
	return nil
}

func (s *Server) handleAdminWatch(w http.ResponseWriter, _ *http.Request) {
	sites := []adminWatchSite{}
	if watch := s.adminWatch(); watch != nil {
		versions, lastPass, complete := watch.StatusSnapshot()
		var at *time.Time
		if !lastPass.IsZero() {
			at = &lastPass
		}
		for _, v := range versions {
			unacked := v.Unacked
			if unacked == nil {
				unacked = []string{}
			}
			sites = append(sites, adminWatchSite{
				Name: v.Name, Origin: v.Origin, Latest: v.Latest, Seq: v.Seq,
				Acked: v.Acked, Unacked: unacked, Epoch: v.Epoch, State: v.State,
				Code: v.Code, LastPass: at, Complete: complete, Gateways: []struct{}{},
			})
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"sites": sites})
}

func (s *Server) handleAdminWatchAck(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Name     string `json:"name"`
		Outpoint string `json:"outpoint"`
	}
	if err := decodeAdminJSONLimit(w, r, &body, maxWatchAckBody); err != nil ||
		strings.TrimSpace(body.Name) == "" || strings.TrimSpace(body.Outpoint) == "" {
		writeCodedError(w, http.StatusBadRequest, "ERR_WATCH_ACK_INVALID", "expected a JSON object with name and outpoint")
		return
	}
	if !s.lockAdminMutation(w, r) {
		return
	}
	s.admin.adminMu.Unlock()
	var result sitewatch.AckResult
	err := sitewatch.ErrWatchUnknown
	if watch := s.adminWatch(); watch != nil {
		result, err = watch.Ack(body.Name, body.Outpoint)
	}
	switch {
	case err == nil:
		writeJSON(w, http.StatusOK, result)
	case errors.Is(err, sitewatch.ErrWatchUnknown):
		writeCodedError(w, http.StatusNotFound, "ERR_WATCH_UNKNOWN", "unknown watched site")
	case errors.Is(err, sitewatch.ErrWatchAckStale):
		writeCodedError(w, http.StatusConflict, "ERR_WATCH_ACK_STALE", "outpoint is not the latest watched version")
	default:
		writeCodedError(w, http.StatusInternalServerError, "ERR_WATCH_STATE", "")
	}
}
