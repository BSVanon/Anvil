package updatepolicy

import (
	"errors"
	"time"
)

// observedMessages defines the precise result vocabulary and the only messages
// that root publishes. The run's diagnostic text stays in the root journal.
var observedMessages = map[string]string{
	"waiting_delay":   "waiting for the automatic update timer",
	"waiting":         "the release delay has not elapsed",
	"backing_off":     "automatic update is backing off after a failure",
	"held_major":      "new major versions require a manual upgrade",
	"skipped":         "automatic update was skipped",
	"failed":          "automatic update failed",
	"needs_attention": "automatic update needs operator attention",
	"installed":       "the release was installed",
	"up_to_date":      "the running release is current",
	"off":             "automatic updates are off",
}

func ObservedMessage(result string) string {
	return observedMessages[result]
}

func (observed Observed) validateDetail() error {
	message := ObservedMessage(observed.Result)
	if observed.Result != "" && message == "" {
		return errors.New("observed state has an invalid result")
	}
	if observed.Message != "" && observed.Message != message {
		return errors.New("observed state has an invalid message")
	}
	if observed.EligibleAt != "" {
		if _, err := time.Parse(time.RFC3339, observed.EligibleAt); err != nil {
			return errors.New("observed state has an invalid eligibility time")
		}
	}
	return nil
}
