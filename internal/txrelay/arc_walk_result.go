package txrelay

import (
	"errors"
	"fmt"
	"strings"
)

type attemptResult struct {
	response       *ARCResponse
	boundResponse  *ARCResponse
	err            error
	reason         string
	cooldownReason string
	duplicate      bool
	// httpStatus is the endpoint's HTTP status when a status query got an
	// answer other than 200; 0 for every other outcome.
	httpStatus int
}

// arcLifecycleOrder is ARC's forward transaction lifecycle. Side states that
// do not say the network holds the transaction remain before SEEN_ON_NETWORK,
// so a later exact REJECTED verdict may finalize them. The same order ranks
// txid-bound answers retained while a broadcaster walk continues.
var arcLifecycleOrder = map[string]int{
	"UNKNOWN":                0,
	"QUEUED":                 1,
	"RECEIVED":               2,
	"STORED":                 3,
	"ANNOUNCED_TO_NETWORK":   4,
	"REQUESTED_BY_NETWORK":   5,
	"SENT_TO_NETWORK":        6,
	"ACCEPTED_BY_NETWORK":    7,
	"SEEN_IN_ORPHAN_MEMPOOL": 8,
	"DOUBLE_SPEND_ATTEMPTED": 9,
	"MINED_IN_STALE_BLOCK":   10,
	"SEEN_ON_NETWORK":        11,
	"MINED":                  12,
	"CONFIRMED":              13,
}

func laterARCStatus(candidate, current string) bool {
	candidateRank, candidateKnown := arcLifecycleOrder[candidate]
	currentRank, currentKnown := arcLifecycleOrder[current]
	return candidateKnown && currentKnown && candidateRank > currentRank
}

func knownARCStatus(status string) bool {
	_, ok := arcLifecycleOrder[status]
	return ok
}

func arcStatusHoldsOnNetwork(status string) bool {
	rank, ok := arcLifecycleOrder[status]
	return ok && rank >= arcLifecycleOrder["SEEN_ON_NETWORK"]
}

func failedAttempt(err error, reason string) attemptResult {
	return attemptResult{err: err, reason: reason}
}

type walkFailure struct {
	host       string
	reason     string
	err        error
	httpStatus int
}

func joinWalkFailures(failures []walkFailure) error {
	if len(failures) == 0 {
		return errors.New("broadcaster walk ended before an endpoint was attempted")
	}
	last := failures[len(failures)-1]
	if len(failures) == 1 {
		return fmt.Errorf("broadcaster %s failed: %w", last.host, last.err)
	}
	earlier := make([]string, 0, len(failures)-1)
	for _, failure := range failures[:len(failures)-1] {
		reason := failure.reason
		if reason == "" {
			reason = "failed"
		}
		earlier = append(earlier, failure.host+": "+reason)
	}
	return fmt.Errorf("broadcasters failed (%s); last %s: %w", strings.Join(earlier, "; "), last.host, last.err)
}

func joinWalkContext(failures []walkFailure, cause error) error {
	if len(failures) == 0 {
		return fmt.Errorf("broadcaster walk ended: %w", cause)
	}
	summaries := make([]string, 0, len(failures))
	for _, failure := range failures {
		reason := failure.reason
		if reason == "" {
			reason = "failed"
		}
		summaries = append(summaries, failure.host+": "+reason)
	}
	return fmt.Errorf("broadcasters failed (%s); walk ended: %w", strings.Join(summaries, "; "), cause)
}

func boundWalkAnswer(response *ARCResponse, err error) (*ARCResponse, error) {
	if response != nil {
		return response, nil
	}
	return nil, err
}
