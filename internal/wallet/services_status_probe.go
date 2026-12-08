package wallet

import (
	"context"
	"errors"
	"fmt"

	"github.com/BSVanon/Anvil/internal/spv"
)

// sourceEvidence is what one probe source's answer says about whether the
// network holds a transaction.
type sourceEvidence int

const (
	// evidenceNotFound counts toward "unknown", and only together with
	// every other source's positive not-found.
	evidenceNotFound sourceEvidence = iota
	// evidenceSighting: a node holds the tx in its mempool or a block.
	evidenceSighting
	// evidenceUnsettled is neither: it blocks "unknown" and alone never
	// gives "known", so with no sighting elsewhere the answer is an error.
	evidenceUnsettled
)

// arcStatusEvidence classifies an ARC record's txStatus; an ARC record is
// never a not-found. The canonical Go toolbox (go-wallet-toolbox v0.192.3
// services/internal/arcade toStatusDetail) answers "known" for every status
// but REJECTED and UNKNOWN, and "unknown" for those two. These services
// answer "known" only for a sighting, because in the toolbox a "known" answer
// to the double-spend re-check (process_confirm_double_spends.go) promotes a
// sending or requeued transaction to unproven and makes its outputs
// spendable (process_external_status.go:369-372, known_tx.go:357-370 and
// 1011-1036). REJECTED and UNKNOWN are not authoritative absence either: an
// endpoint's verdict on one submission, or the node's BSV broadcaster's "no
// network verdict" and "parent rejected" (txrelay bsv_broadcaster.go
// mapBSVStatus). The toolbox's UnFail and status synchronization would
// release inputs on an "unknown", so here they are unsettled.
//
//	ARC txStatus             canonical Go   these services
//	MINED, IMMUTABLE         mined          sighting
//	SEEN_ON_NETWORK          known          sighting
//	SEEN_MULTIPLE_NODES      known          sighting
//	SEEN_ON_MULTIPLE_NODES   known          sighting
//	STUMP_PROCESSING         known          sighting
//	CONFIRMED (Anvil-side)   (none)         sighting
//	REJECTED                 unknown        unsettled
//	UNKNOWN                  unknown        unsettled
//	QUEUED (Anvil-side)      (none)         unsettled
//	RECEIVED                 known          unsettled
//	STORED                   known          unsettled
//	ANNOUNCED_TO_NETWORK     known          unsettled
//	REQUESTED_BY_NETWORK     known          unsettled
//	SENT_TO_NETWORK          known          unsettled
//	ACCEPTED_BY_NETWORK      known          unsettled
//	SEEN_IN_ORPHAN_MEMPOOL   known          unsettled
//	DOUBLE_SPEND_ATTEMPTED   known          unsettled
//	MINED_IN_STALE_BLOCK     known          unsettled
//	PENDING_RETRY            known          unsettled
//	any other status         known          unsettled
//
// CONFIRMED and QUEUED are not canonical arcade constants: they are Anvil-side
// lifecycle names (txrelay arc_walk_result.go arcLifecycleOrder), where
// CONFIRMED ranks above MINED. The other sightings are the statuses the
// toolbox itself takes as network evidence (SEEN_ON_NETWORK,
// SEEN_MULTIPLE_NODES, SEEN_ON_MULTIPLE_NODES, STUMP_PROCESSING), plus the
// mined ones.
func arcStatusEvidence(status string) sourceEvidence {
	switch status {
	case "MINED", "IMMUTABLE", "CONFIRMED",
		"SEEN_ON_NETWORK", "SEEN_MULTIPLE_NODES", "SEEN_ON_MULTIPLE_NODES", "STUMP_PROCESSING":
		return evidenceSighting
	default:
		return evidenceUnsettled
	}
}

// answerEvidence classifies one source's answer. The only not-found is a
// source's positive not-found (Found false): every ARC status endpoint
// answering HTTP 404, or WhatsOnChain answering 404. A WhatsOnChain record is
// a sighting: it serves mempool and mined transactions only. Any answer from a
// source this table does not know is unsettled. An answer that names a block
// but is not a sighting (a stale block, or a not-found that still names one)
// is unsettled too: its proof may be checked, but it is not a not-found.
func answerEvidence(answer spv.TxSourceAnswer) sourceEvidence {
	if answer.Err != nil {
		return evidenceUnsettled
	}
	kind := evidenceUnsettled
	switch answer.Source {
	case spv.BEEFSourceARC:
		kind = evidenceNotFound
		if answer.Found {
			kind = arcStatusEvidence(answer.Status)
		}
	case spv.BEEFSourceWoC:
		kind = evidenceNotFound
		if answer.Found {
			kind = evidenceSighting
		}
	}
	if (answer.Mined || answer.BlockEvidence) && kind != evidenceSighting {
		kind = evidenceUnsettled
	}
	return kind
}

// upstreamView is every probe source's answer about one txid, combined.
type upstreamView struct {
	seen      bool // some source sights the tx in a mempool or a block
	block     bool // some source names a block for the tx
	unsettled bool // some source failed or answered neither way
}

func combineAnswers(answers []spv.TxSourceAnswer) upstreamView {
	// No answer at all is not "every source positively does not know it".
	view := upstreamView{unsettled: len(answers) == 0}
	for _, answer := range answers {
		if answer.Err == nil && answer.Found && (answer.Mined || answer.BlockEvidence) {
			view.block = true
		}
		switch answerEvidence(answer) {
		case evidenceSighting:
			view.seen = true
		case evidenceUnsettled:
			view.unsettled = true
		}
	}
	return view
}

// probeUpstream asks every probe source about a txid. No evidence source, or
// a panic in one, is an error; a single source's fault is part of the view.
func probeUpstream(ctx context.Context, evidence chainEvidence, key string) (view upstreamView, err error) {
	if evidence == nil {
		return upstreamView{}, errors.New("no chain evidence source")
	}
	defer func() {
		if recovered := recover(); recovered != nil {
			view, err = upstreamView{}, errors.New("status probe failed unexpectedly")
		}
	}()
	return combineAnswers(evidence.ProbeTxSources(ctx, key)), nil
}

// walletFault keeps a cause's text out of an error: an upstream or store
// error can carry the txid, a request URL or a file path, and the toolbox
// logs the error text it is given (I6, counts-only logs). errors.Is and
// errors.As still reach the cause.
type walletFault struct {
	what  string
	cause error
}

func (e *walletFault) Error() string { return e.what }
func (e *walletFault) Unwrap() error { return e.cause }

func hideCause(what string, causes ...error) error {
	return &walletFault{what: what, cause: errors.Join(causes...)}
}

// recoveredProof turns a panic while a proof is read or checked into a
// refusal, never a crash.
func recoveredProof(err *error) {
	if recovered := recover(); recovered != nil {
		*err = fmt.Errorf("%w: the proof could not be read", errProofRefused)
	}
}
