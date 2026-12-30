package api

import (
	"net/http"
	"strings"

	"github.com/BSVanon/Anvil/internal/beefscan"
	"github.com/BSVanon/Anvil/internal/counters"
	"github.com/BSVanon/Anvil/internal/errclass"
	"github.com/BSVanon/Anvil/internal/netguard"
	"github.com/BSVanon/Anvil/internal/refusallog"
	"github.com/BSVanon/Anvil/internal/spv"
	"github.com/BSVanon/Anvil/internal/txrelay"
)

// --- Broadcast ---

// Consumer-friendly derived status values for POST /broadcast responses.
// Wallets and app consumers use this single field for failover decisions
// without having to read the individual ARC state bits.
const (
	BroadcastStatusPropagated    = "propagated"     // reached miners (SEEN_ON_NETWORK or MINED)
	BroadcastStatusQueued        = "queued"         // ARC has it, pre-SEEN state — will propagate
	BroadcastStatusValidatedOnly = "validated-only" // BEEF valid, no miner submission performed
	BroadcastStatusRejected      = "rejected"       // BEEF invalid OR ARC rejected
)

// BroadcastResponse is the structured response from POST /broadcast.
type BroadcastResponse struct {
	TxID       string     `json:"txid"`
	Status     string     `json:"status"` // derived summary: see BroadcastStatus* constants
	Confidence string     `json:"confidence"`
	Stored     bool       `json:"stored"`
	Mempool    bool       `json:"mempool"`
	ARC        *ARCStatus `json:"arc,omitempty"`
	Message    string     `json:"message,omitempty"`
}

// ARCStatus is the structured ARC submission result.
type ARCStatus struct {
	Submitted    bool   `json:"submitted"`
	AlreadyKnown bool   `json:"already_known,omitempty"`
	TxStatus     string `json:"tx_status,omitempty"`
	Error        string `json:"error,omitempty"`
}

// deriveBroadcastStatus maps the full response state to the consumer-facing
// status summary. DOUBLE_SPEND_ATTEMPTED is non-final and queues unless the
// duplicate probe has already replaced it with MINED.
func deriveBroadcastStatus(confidence string, arc *ARCStatus) string {
	if confidence == spv.ConfidenceInvalid {
		return BroadcastStatusRejected
	}
	if arc != nil && arc.Submitted {
		switch arc.TxStatus {
		case "REJECTED":
			return BroadcastStatusRejected
		case "SEEN_ON_NETWORK", "MINED":
			return BroadcastStatusPropagated
		default:
			// Any other ARC state (RECEIVED, STORED, ANNOUNCED_TO_NETWORK,
			// ACCEPTED_BY_NETWORK, SENT_TO_NETWORK, etc.) means ARC has the
			// tx and will propagate — wallet should treat as queued, not
			// as a failure.
			return BroadcastStatusQueued
		}
	}
	return BroadcastStatusValidatedOnly
}

func (s *Server) handleBroadcast(w http.ResponseWriter, r *http.Request) {
	beefBytes, err := readBEEF(r)
	if err != nil {
		s.logger.Debug("invalid broadcast BEEF", "error_class", errclass.ErrorClass(err))
		writeError(w, http.StatusBadRequest, "invalid BEEF request")
		return
	}

	result, err := s.validator.ValidateBEEF(r.Context(), beefBytes)
	if err != nil {
		s.logger.Debug("broadcast BEEF validation failed", "error_class", errclass.ErrorClass(err))
		writeError(w, http.StatusInternalServerError, "BEEF validation failed")
		return
	}

	// /broadcast is SPV-validation-first: a BEEF Anvil cannot verify against its
	// local header chain is rejected. Clients must send a proof-carrying BEEF
	// (the SPV contract) — a bare transaction has no ancestry to validate and is
	// refused here rather than relayed blind.
	if result.Confidence == spv.ConfidenceInvalid {
		writeBroadcastInvalid(w, r, result)
		return
	}

	resp := BroadcastResponse{
		TxID:       result.TxID,
		Confidence: result.Confidence,
		Message:    result.Message,
	}
	// What is stored and relayed is the BEEF validated: the subject and the
	// ancestry its verification read, with one canonical BUMP per block,
	// never transactions or proofs the validation dropped.
	beefBytes = result.BEEF

	if result.Confidence == spv.ConfidenceSPVVerified || result.Confidence == spv.ConfidencePartiallyVerified {
		// A skipped write still means a copy is cached: an existing proven one is kept.
		if _, err := s.cacheBEEF(beefBytes); err != nil {
			s.logger.Error("failed to store BEEF", "error_class", netguard.ErrorClass(err))
		} else {
			resp.Stored = true
		}
	}

	if s.broadcaster != nil {
		if _, err := s.broadcaster.BroadcastBEEF(beefBytes); err != nil {
			s.logger.Error("mempool add failed", "error_class", netguard.ErrorClass(err))
		} else {
			resp.Mempool = true
		}

		if r.URL.Query().Get("arc") == "true" {
			arcStatus := &ARCStatus{}
			// Hand ARC the tx parsed from the (already-validated) BEEF so it goes
			// out as extended format — the input ancestry travels with it and ARC
			// needn't fetch parents (avoids ARC's "460 Missing input scripts" on a
			// 0-conf parent). The BEEF validated above, so this parse is safe.
			tx, perr := safeParseBEEF(beefBytes)
			if perr != nil {
				s.logger.Debug("parse broadcast BEEF for ARC failed", "error_class", netguard.ErrorClass(perr))
				arcStatus.Error = "transaction could not be submitted to ARC"
			} else {
				arcResult, aerr := s.broadcaster.BroadcastToARCTxContextWithOptions(r.Context(), tx, txrelay.SubmitOptions{
					ResolveDuplicates: true,
				})
				if aerr != nil {
					// Configuration error (e.g. ARC not wired). Submitted stays false.
					s.logger.Debug("ARC broadcast failed", "error_class", errclass.ErrorClass(aerr))
					arcStatus.Error = "transaction could not be submitted to ARC"
				} else if arcResult.Status == "error" {
					// Transport failure — BroadcastToARCTx swallows the HTTP error
					// into a result with Status="error". We don't know whether the tx
					// reached ARC, so "Submitted=false" is the honest answer and
					// deriveBroadcastStatus lands on "validated-only" (wallet should
					// retry via a different upstream).
					arcStatus.Submitted = false
					s.logger.Debug("ARC broadcast returned an error")
					arcStatus.Error = "transaction could not be submitted to ARC"
				} else {
					arcStatus.Submitted = true
					arcStatus.AlreadyKnown = arcResult.AlreadyKnown
					arcStatus.TxStatus = arcResult.Status
				}
			}
			resp.ARC = arcStatus
		}
	}

	resp.Status = deriveBroadcastStatus(resp.Confidence, resp.ARC)
	// Counted when the broadcaster walk took it and nothing refused it: an
	// ARC REJECTED answer or an invalid BEEF is not a broadcast accepted.
	if resp.Mempool && resp.Status != BroadcastStatusRejected {
		counters.Broadcasts.Inc()
	}
	writeJSON(w, http.StatusOK, resp)
}

// writeBroadcastInvalid is POST /broadcast's 422 for a BEEF the validator
// refused. The paid handler and the check before a payment offer share it.
func writeBroadcastInvalid(w http.ResponseWriter, r *http.Request, result *spv.Result) {
	if strings.HasPrefix(result.Message, beefscan.Code+":") {
		refusallog.Log(r, http.StatusUnprocessableEntity, refusallog.ReasonBroadcastTooComplex)
	}
	writeJSON(w, http.StatusUnprocessableEntity, BroadcastResponse{
		TxID:       result.TxID,
		Status:     deriveBroadcastStatus(result.Confidence, nil),
		Confidence: result.Confidence,
		Message:    result.Message,
	})
}
