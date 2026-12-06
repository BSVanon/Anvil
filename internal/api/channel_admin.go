package api

import (
	"context"
	"net/http"
	"strconv"

	"github.com/BSVanon/Anvil/internal/channels"
	"github.com/BSVanon/Anvil/internal/doctor"
)

// CH2-F: the operator's channel routes, behind the admin mux's operator
// guard, with CLI parity in `anvil channels`. They serve metadata only; no
// BEEF, key or signature leaves through them, and the payer's identity key
// is seen by the operator alone.

type channelListResponse struct {
	Channels []channels.Summary `json:"channels"`
	Next     string             `json:"next"`
	Total    int                `json:"total"`
}

func (s *Server) handleAdminChannels(w http.ResponseWriter, r *http.Request) {
	service := s.channelService()
	if service == nil {
		writeChannelsDisabled(w)
		return
	}
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	after := r.URL.Query().Get("after")
	if after != "" && !channels.ValidChannelID(after) {
		writeChannelCode(w, http.StatusBadRequest, channels.CodeMalformed)
		return
	}
	page, next, total := service.List(after, limit)
	writeJSON(w, http.StatusOK, channelListResponse{Channels: page, Next: next, Total: total})
}

func (s *Server) handleAdminChannel(w http.ResponseWriter, r *http.Request) {
	service, id, ok := s.adminChannelTarget(w, r)
	if !ok {
		return
	}
	summary, err := service.Describe(id)
	if err != nil {
		writeChannelAdminError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, summary)
}

// handleAdminChannelClose closes at the latest split now, through the
// scheduler path, and answers like the payer's cooperative close.
func (s *Server) handleAdminChannelClose(w http.ResponseWriter, r *http.Request) {
	service, id, ok := s.adminChannelTarget(w, r)
	if !ok {
		return
	}
	record, err := service.OperatorClose(r.Context(), id)
	if err != nil {
		writeChannelAdminError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, channelCloseResponse{ChannelID: record.ChannelID, TxID: record.CloseTxID, State: record.State})
}

// handleAdminChannelReturn is the Q2 mark: the deposit goes back to the payer
// on its next close with returnSig, and the scheduler leaves the channel alone.
func (s *Server) handleAdminChannelReturn(w http.ResponseWriter, r *http.Request) {
	service, id, ok := s.adminChannelTarget(w, r)
	if !ok {
		return
	}
	if _, err := service.MarkReturn(r.Context(), id); err != nil {
		writeChannelAdminError(w, err)
		return
	}
	summary, err := service.Describe(id)
	if err != nil {
		writeChannelAdminError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, summary)
}

func (s *Server) adminChannelTarget(w http.ResponseWriter, r *http.Request) (*channels.Service, string, bool) {
	service := s.channelService()
	if service == nil {
		writeChannelsDisabled(w)
		return nil, "", false
	}
	id := r.PathValue("id")
	if !channels.ValidChannelID(id) {
		writeChannelCode(w, http.StatusBadRequest, channels.CodeMalformed)
		return nil, "", false
	}
	return service, id, true
}

func writeChannelsDisabled(w http.ResponseWriter) {
	writeCodedError(w, http.StatusNotFound, "ERR_CHANNELS_DISABLED", "Payment channels are not enabled on this node.")
}

// writeChannelAdminError maps a service error for the operator: unknown is
// 404, a state refusal 409, an unavailable record 503; the body is the code.
func writeChannelAdminError(w http.ResponseWriter, err error) {
	switch channels.ErrorCode(err) {
	case channels.CodeUnknownChannel:
		writeChannelCode(w, http.StatusNotFound, channels.CodeUnknownChannel)
	case channels.CodeNothingToClose:
		writeChannelCode(w, http.StatusConflict, channels.CodeNothingToClose)
	case channels.CodeClosed:
		writeChannelCode(w, http.StatusConflict, channels.CodeClosed)
	case channels.CodeNotCredited:
		writeChannelCode(w, http.StatusConflict, channels.CodeNotCredited)
	case channels.CodeStale:
		writeChannelCode(w, http.StatusConflict, channels.CodeStale)
	case channels.CodeUnavailable:
		writeChannelCode(w, http.StatusServiceUnavailable, channels.CodeUnavailable)
	case channels.CodeMalformed:
		writeChannelCode(w, http.StatusBadRequest, channels.CodeMalformed)
	default:
		writeChannelCode(w, http.StatusInternalServerError, "internal")
	}
}

// adminDoctorChannelResults is the doctor's channels section: nil with
// channels off, otherwise one row per manifest id with its count.
func (s *Server) adminDoctorChannelResults(ctx context.Context) []doctor.Result {
	service := s.channelService()
	if service == nil {
		return nil
	}
	counts := service.DoctorCounts(ctx)
	warnWhen := func(bad bool) doctor.Status {
		if bad {
			return doctor.StatusWarn
		}
		return doctor.StatusOK
	}
	return []doctor.Result{
		{ID: "channels.scheduler", Status: warnWhen(!counts.SchedulerRunning), Fields: map[string]any{"running": counts.SchedulerRunning}},
		{ID: "channels.overdue", Status: warnWhen(counts.Overdue > 0), Fields: map[string]any{"count": counts.Overdue}},
		{ID: "channels.near_lock", Status: warnWhen(counts.NearLock > 0), Fields: map[string]any{"count": counts.NearLock}},
		{ID: "channels.stale_tip", Status: warnWhen(counts.TipStale), Fields: map[string]any{"stale": counts.TipStale, "age_minutes": counts.TipAgeMinutes}},
		{ID: "channels.terminal", Status: doctor.StatusOK, Fields: map[string]any{"count": counts.Terminal}},
		{ID: "channels.write_uncertain", Status: warnWhen(counts.WriteUncertain > 0), Fields: map[string]any{"count": counts.WriteUncertain}},
		{ID: "channels.recheck", Status: warnWhen(counts.AwaitingRecheck > 0 || counts.AwaitingWithUpdate > 0),
			Fields: map[string]any{"count": counts.AwaitingRecheck, "with_update": counts.AwaitingWithUpdate}},
		{ID: "channels.earnings_refused", Status: warnWhen(counts.EarningsRefused > 0), Fields: map[string]any{"count": counts.EarningsRefused}},
	}
}

// channelStats is the operator's /stats section: the scheduler's counts and
// the doctor counts, numbers only.
func (s *Server) channelStats(ctx context.Context) map[string]any {
	service := s.channelService()
	if service == nil {
		return nil
	}
	counts := service.DoctorCounts(ctx)
	stats := map[string]any{
		"channels": counts.Channels, "overdue": counts.Overdue, "near_lock": counts.NearLock,
		"write_uncertain": counts.WriteUncertain, "awaiting_recheck": counts.AwaitingRecheck, "awaiting_with_update": counts.AwaitingWithUpdate,
		"earnings_refused": counts.EarningsRefused, "scheduler_running": counts.SchedulerRunning,
		"terminal": counts.Terminal, "tip_stale": counts.TipStale, "tip_age_minutes": counts.TipAgeMinutes,
	}
	if health, ok := service.SchedulerHealth(); ok {
		stats["pending"] = health.Pending
		stats["unconfirmed"] = health.Unconfirmed
		stats["earnings_pending"] = health.EarningsPending
		stats["last_height"] = health.LastHeight
	}
	return stats
}
