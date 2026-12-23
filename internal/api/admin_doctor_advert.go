package api

import (
	"net/url"
	"time"

	"github.com/BSVanon/Anvil/internal/doctor"
	"github.com/BSVanon/Anvil/internal/overlay/federation"
	"github.com/bsv-blockchain/go-overlay-discovery-services/pkg/utils"
)

// AdvertDoctorState is the operator-visible SHIP/SLAP mint-gate snapshot.
type AdvertDoctorState struct {
	Advertising        bool
	PublicURL          string
	PausedReason       string
	FailureStreak      int
	NextAllowed        time.Time
	FundingUnavailable bool
}

func (s *Server) adminDoctorAdvertResults() []doctor.Result {
	if s.admin.cfg.FederationAdvert == nil {
		return nil
	}
	state := s.admin.cfg.FederationAdvert()
	if !state.Advertising {
		return []doctor.Result{{ID: "federation.advert_url", Status: doctor.StatusSkipped, Code: doctor.CodeNotApplicable}}
	}
	status := doctor.StatusOK
	summary := "SHIP/SLAP advertisement URL and mint gate are healthy"
	advertisable := utils.IsAdvertisableURI(state.PublicURL)
	switch {
	case state.PausedReason == doctor.AdvertJournalUnavailableReason:
		status = doctor.StatusWarn
		summary = doctor.AdvertJournalUnavailableSummary
	case !advertisable:
		status = doctor.StatusWarn
		summary = federation.HostingURLNotAdvertisableMessage
	case state.FundingUnavailable:
		status = doctor.StatusWarn
		summary = doctor.AdvertFundingSummary
		if state.PausedReason == doctor.AdvertFundingUnconfirmedReason {
			summary = doctor.AdvertFundingUnconfirmedSummary
		}
	case state.FailureStreak >= 3:
		status = doctor.StatusWarn
		summary = "SHIP/SLAP advertisement mint failures are backing off"
	}
	fields := map[string]any{
		"public_url":     state.PublicURL,
		"advertisable":   advertisable,
		"failure_streak": state.FailureStreak,
	}
	parsedURL, parseErr := url.Parse(state.PublicURL)
	if parseErr != nil || parsedURL.Hostname() == "" {
		delete(fields, "public_url")
	}
	if state.PausedReason != "" {
		fields["paused_reason"] = state.PausedReason
	}
	if !state.NextAllowed.IsZero() {
		fields["next_allowed"] = state.NextAllowed.UTC().Format(time.RFC3339)
	}
	return []doctor.Result{{ID: "federation.advert_url", Status: status, Summary: summary, Fields: fields}}
}
