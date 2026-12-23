package api

import (
	"context"
	"errors"
	"io"
	"net/http"
	"slices"
	"strconv"
	"sync"
	"time"
)

// POST /admin/alerts/test sends one test notification to each operator
// notification target the running node has configured: the alert webhook
// (ops.alert_webhook_url), the monitor ping (monitor.ping_url) and, only when
// named, the monitor fail URL (monitor.fail_url). The answer carries a fixed
// code per target, never raw error text and never a URL.

// alertTestInterval is the least time between two tests on one node, shared by
// every target.
const alertTestInterval = time.Minute

// Targets, in the order the answer lists them.
const (
	alertTargetWebhook = "webhook"
	alertTargetPing    = "ping"
	alertTargetFail    = "fail"
)

var alertTargetOrder = []string{alertTargetWebhook, alertTargetPing, alertTargetFail}

// alertTargetKeys maps each target to the setting that configures it. A key in
// restart_needed_keys means the running node holds a different value.
var alertTargetKeys = map[string]string{
	alertTargetWebhook: "ops.alert_webhook_url",
	alertTargetPing:    "monitor.ping_url",
	alertTargetFail:    "monitor.fail_url",
}

// alertLabelKey is the setting whose running value the webhook body carries.
const alertLabelKey = "ops.alert_label"

// AlertTestConfig holds the test senders for the running node's notification
// targets. A nil sender means that target is not set. A sender makes one
// request and returns "" on success, otherwise a fixed error code (the same
// words as the doctor row's last_error); it never returns raw error text.
type AlertTestConfig struct {
	Webhook func(context.Context) string
	Ping    func(context.Context) string
	Fail    func(context.Context) string
}

func (c AlertTestConfig) sender(target string) func(context.Context) string {
	switch target {
	case alertTargetWebhook:
		return c.Webhook
	case alertTargetPing:
		return c.Ping
	case alertTargetFail:
		return c.Fail
	}
	return nil
}

type adminAlertTestRequest struct {
	Targets []string `json:"targets"`
}

type adminAlertTestResult struct {
	Target string `json:"target"`
	Sent   bool   `json:"sent"`
	Error  string `json:"error,omitempty"`
}

// alertTestLimiter is the one per-node limit. A refused request does not
// consume it.
type alertTestLimiter struct {
	mu   sync.Mutex
	last time.Time
}

// take consumes the limit and returns 0, or returns the time left.
func (l *alertTestLimiter) take(now time.Time) time.Duration {
	l.mu.Lock()
	defer l.mu.Unlock()
	if !l.last.IsZero() {
		if left := alertTestInterval - now.Sub(l.last); left > 0 {
			return left
		}
	}
	l.last = now
	return 0
}

func (s *Server) handleAdminAlertTest(w http.ResponseWriter, r *http.Request) {
	var request adminAlertTestRequest
	if err := decodeAdminJSON(w, r, &request); err != nil && !errors.Is(err, io.EOF) { // io.EOF: no body
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			writeAdminDecodeError(w, err, "")
			return
		}
		writeCodedError(w, http.StatusBadRequest, "ERR_ALERT_TEST_INVALID", "The request body must be empty or {\"targets\":[\"webhook\",\"ping\",\"fail\"]}.")
		return
	}
	cfg := s.admin.cfg.AlertTest
	targets, named := alertTestTargets(request.Targets)
	if targets == nil {
		writeCodedError(w, http.StatusBadRequest, "ERR_ALERT_TEST_INVALID", "A target must be one of webhook, ping or fail.")
		return
	}
	pending := s.alertTestRestartKeys()
	if !named { // every configured target except fail; a not yet applied one is pending
		targets = targets[:0]
		for _, target := range alertTargetOrder[:2] {
			switch {
			case slices.Contains(pending, alertTargetKeys[target]):
				targets = append(targets, target)
			case cfg.sender(target) != nil:
				targets = append(targets, target)
			}
		}
	}
	if slices.Contains(targets, alertTargetWebhook) && slices.Contains(pending, alertLabelKey) {
		// the webhook body carries the running label; a saved one is not running yet
		writeCodedError(w, http.StatusConflict, "ERR_ALERT_TEST_RESTART_PENDING", "The alert label changed and needs a restart; testing now would send the old label.")
		return
	}
	for _, target := range targets {
		if slices.Contains(pending, alertTargetKeys[target]) {
			writeCodedError(w, http.StatusConflict, "ERR_ALERT_TEST_RESTART_PENDING", "A target's setting changed and needs a restart; testing now would test the old value.")
			return
		}
	}
	for _, target := range targets {
		if cfg.sender(target) == nil {
			writeCodedError(w, http.StatusConflict, "ERR_ALERT_TEST_NOT_CONFIGURED", "A requested notification target is not set on this node.")
			return
		}
	}
	if len(targets) == 0 {
		writeCodedError(w, http.StatusConflict, "ERR_ALERT_TEST_NOT_CONFIGURED", "No notification target is set on this node.")
		return
	}
	if left := s.admin.alertTest.take(s.admin.now()); left > 0 {
		w.Header().Set("Retry-After", strconv.Itoa(int((left+time.Second-1)/time.Second)))
		writeCodedError(w, http.StatusTooManyRequests, "ERR_ALERT_TEST_RATE", "A test was sent less than a minute ago; try again later.")
		return
	}
	results := make([]adminAlertTestResult, 0, len(targets))
	for _, target := range targets {
		code := cfg.sender(target)(r.Context())
		results = append(results, adminAlertTestResult{Target: target, Sent: code == "", Error: code})
	}
	writeJSON(w, http.StatusOK, map[string]any{"results": results})
}

// alertTestTargets returns the requested targets deduplicated in answer order,
// and whether any were named. It returns nil for an unknown target.
func alertTestTargets(names []string) (targets []string, named bool) {
	targets = []string{}
	for _, name := range names {
		if !slices.Contains(alertTargetOrder, name) {
			return nil, false
		}
	}
	for _, target := range alertTargetOrder {
		if slices.Contains(names, target) {
			targets = append(targets, target)
		}
	}
	return targets, len(names) > 0
}

// alertTestRestartKeys is the settings that are saved but not yet applied.
func (s *Server) alertTestRestartKeys() []string {
	if restartNeeded := s.admin.cfg.RestartNeededKeys; restartNeeded != nil {
		return restartNeeded()
	}
	return nil
}
