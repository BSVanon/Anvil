// Package doctor defines the structured, daemon-safe doctor report shared by
// the operator API and the command-line report mode.
package doctor

import (
	"sort"
	"time"
)

// Status is the stable outcome vocabulary of a structured doctor result.
type Status string

const (
	StatusOK       Status = "ok"
	StatusWarn     Status = "warn"
	StatusFail     Status = "fail"
	StatusSkipped  Status = "skipped"
	StatusRootOnly Status = "root-only"
)

const AdvertJournalUnavailableReason = "advert_journal_unavailable"
const AdvertJournalUnavailableSummary = "The node advert journal is unavailable, so SHIP/SLAP publication is paused."

const AdvertFundingReason = "advert_no_verified_funding"
const AdvertFundingUnconfirmedReason = "advert_funding_unconfirmed"
const AdvertFundingUnconfirmedSummary = "A wallet coin that can fund SHIP/SLAP advertisements is waiting for confirmation. Wait for the next block."

const AdvertFundingSummary = "SHIP/SLAP advertisement mints need verified funding. Fund the node with a mined coin."

// Code is the closed reason vocabulary used when a check cannot return its
// normal observation or the report boundary rejects an observation.
type Code string

const (
	CodeNotApplicable Code = "not_applicable"
	CodeNotConfigured Code = "not_configured"
	CodeUnavailable   Code = "unavailable"
	CodeTimeout       Code = "timeout"
	CodeInvalidResult Code = "invalid_result"
	CodeRedacted      Code = "redacted"
)

// Result is one check outcome. Fields is filtered through the per-ID
// allowlist before a report leaves this package.
type Result struct {
	Section string         `json:"section"`
	ID      string         `json:"id"`
	Status  Status         `json:"status"`
	Code    Code           `json:"code,omitempty"`
	Summary string         `json:"summary"`
	Fields  map[string]any `json:"fields,omitempty"`
}

// Report is the common CLI/API representation.
type Report struct {
	Healthy     bool      `json:"healthy"`
	GeneratedAt time.Time `json:"generated_at"`
	Results     []Result  `json:"results"`
}

var registeredHealthResultIDs = map[string]string{
	"wallet":              "wallet.responding",
	"mempool_monitor":     "mempool.monitor",
	"overlay_member_sync": "overlay.member_sync",
	"overlay_member_peer": "overlay.member_peer",
	"brc105_recovery":     "payments.brc105_recovery",
}

// RegisteredHealthResult maps a daemon health registry observation to its
// structured doctor row without copying the registry's operator message.
func RegisteredHealthResult(name string, healthy bool) (Result, bool) {
	id := registeredHealthResultIDs[name]
	if id == "" {
		return Result{}, false
	}
	status, summary := StatusOK, "registered subsystem is healthy"
	if !healthy {
		status, summary = StatusWarn, "registered subsystem is unhealthy"
	}
	return Result{ID: id, Status: status, Summary: summary}, true
}

// HealthyResults reports whether no result fails and no warning mirrors a
// registered subsystem check.
func HealthyResults(results []Result) bool {
	for _, result := range results {
		if result.Status == StatusFail || result.Status == StatusWarn && registeredHealthResultID(result.ID) {
			return false
		}
	}
	return true
}

func registeredHealthResultID(id string) bool {
	for _, registeredID := range registeredHealthResultIDs {
		if id == registeredID {
			return true
		}
	}
	return false
}

func sortResults(results []Result) {
	sort.SliceStable(results, func(i, j int) bool {
		if results[i].Section != results[j].Section {
			return results[i].Section < results[j].Section
		}
		if results[i].ID != results[j].ID {
			return results[i].ID < results[j].ID
		}
		return resultItem(results[i]) < resultItem(results[j])
	})
}

func resultItem(result Result) string {
	for _, key := range []string{"path_kind", "host", "item", "unit", "seed"} {
		if value, ok := result.Fields[key].(string); ok {
			return value
		}
	}
	return ""
}

func fallbackResult(def Definition, configured bool) Result {
	status, code := StatusSkipped, CodeNotConfigured
	if def.RootOnly {
		status, code = StatusRootOnly, ""
	} else if configured {
		code = def.FallbackCode
	}
	return Result{ID: def.ID, Status: status, Code: code}
}
