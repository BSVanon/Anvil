package opsalert

import (
	"context"
	"encoding/json"
	"net/http"
	"time"

	"github.com/BSVanon/Anvil/internal/doctor"
)

// testSummary is the summary of the one test POST. Its status is "ok".
const testSummary = "test alert"

// SendTest makes one POST to the running webhook URL with the fixed alert body
// (row ops.alert_webhook, status ok, summary "test alert"), through the same
// client, timeout and redirect rules as a real alert. It returns "" when the
// receiver answered 2xx, otherwise a fixed code from doctor.OpsErrorCodes (or
// "canceled"); nothing it returns names the URL.
//
// A test is outside the per-row rate limit and changes no row state, so it
// never delays or replaces a real alert that is still owed. Only the doctor
// row's last_error reflects it: a failed test sets it, a success clears it
// while no real POST is still owed.
func (n *Notifier) SendTest(ctx context.Context) string {
	if !n.Enabled() {
		return "other"
	}
	body, err := json.Marshal(alertBody{
		Node: n.cfg.NodeName, Label: n.cfg.Label, Row: doctor.OpsAlertWebhookID,
		Status: string(doctor.StatusOK), Summary: testSummary, At: n.now().UTC().Format(time.RFC3339),
	})
	if err != nil {
		return "other"
	}
	code := n.send(ctx, http.MethodPost, n.cfg.WebhookURL, body)
	n.recordTest(code)
	return code
}

// recordTest keeps the outcome of one test POST for the doctor row's
// last_error. A canceled test says nothing about the receiver.
func (n *Notifier) recordTest(code string) {
	if code == "canceled" {
		return
	}
	n.mu.Lock()
	n.testFailure = code
	n.mu.Unlock()
}
