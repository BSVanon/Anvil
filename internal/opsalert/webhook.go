package opsalert

import (
	"context"
	"encoding/json"
	"net/http"
	"sort"
	"time"

	"github.com/BSVanon/Anvil/internal/doctor"
)

// alertBody is the one fixed webhook body. Nothing else is ever sent: no
// address, key, path, raw error, peer list or dynamic row text. Summary is one
// of three constants, chosen by status. Node is omitted when the node has no
// name, and Label unless the operator set ops.alert_label.
type alertBody struct {
	Node    string `json:"node,omitempty"`
	Label   string `json:"label,omitempty"`
	Row     string `json:"row"`
	Status  string `json:"status"`
	Summary string `json:"summary"`
	At      string `json:"at"`
}

// rowState is what the webhook knows about one doctor row id.
type rowState struct {
	notified    doctor.Status // the status the operator last received; ok before any POST
	lastAttempt time.Time     // the last POST attempt, successful or not
}

type observation struct {
	status doctor.Status
}

// summaryFor is the body's summary: a constant per status. A row's own
// summary can carry a txid, outpoint, topic or host, so it never reaches the
// body.
func summaryFor(status doctor.Status) string {
	switch status {
	case doctor.StatusFail:
		return "check is failing"
	case doctor.StatusWarn:
		return "check needs attention"
	}
	return "check is back to normal"
}

func (n *Notifier) webhookOnce(ctx context.Context) {
	rows, ok := n.collect(ctx)
	if !ok {
		return
	}
	n.evaluate(ctx, rows)
}

// evaluate takes the rows of one completed doctor collection and posts for each
// row id whose status differs from what the operator last received. A row not
// yet seen counts as ok, so the first pass after boot posts only for rows
// already warn or fail. After a POST attempt a row waits the minimum interval;
// a change meanwhile is folded into the next allowed POST, which carries the
// latest status. A failed POST is not marked delivered, and is tried again only
// after that interval.
//
// An Optional doctor row is left out of the collection once it resolves, and a
// non-Optional row is always present (the collector makes a fallback result).
// So a row id the operator was last told is warn or fail that is now absent
// from the collection has recovered, and counts as ok. evaluate tells that
// apart from a collection that did not complete by what it is given: collect
// hands over rows only when the collection finished (no panic, no cancelled
// or expired context), and an empty list is a failed collection, because a
// finished one always carries the non-Optional rows. Such a collection
// changes nothing. A row that is present but could not be observed
// (unavailable, root-only) is neither recovered nor changed.
func (n *Notifier) evaluate(ctx context.Context, rows []doctor.Result) {
	if len(rows) == 0 || ctx.Err() != nil {
		return
	}
	now := n.now() // the monotonic reading is kept for the interval maths
	seen, present := observe(rows)
	for id, state := range n.rows {
		if present[id] {
			continue
		}
		if state.notified != doctor.StatusOK {
			seen[id] = observation{status: doctor.StatusOK}
		} else {
			n.settled(id) // nothing was delivered for it, so nothing is pending
		}
	}
	ids := make([]string, 0, len(seen))
	for id := range seen {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	posts := 0
	for _, id := range ids {
		state := n.rows[id]
		if state == nil {
			state = &rowState{notified: doctor.StatusOK}
			n.rows[id] = state
		}
		current := seen[id]
		if current.status == state.notified {
			n.settled(id)
			continue
		}
		if !state.lastAttempt.IsZero() && now.Sub(state.lastAttempt) < n.cfg.MinInterval {
			continue
		}
		if posts == maxPostsPerPass || ctx.Err() != nil {
			return
		}
		posts++
		state.lastAttempt = now
		body, err := json.Marshal(alertBody{
			Node: n.cfg.NodeName, Label: n.cfg.Label, Row: id, Status: string(current.status),
			Summary: summaryFor(current.status), At: now.UTC().Format(time.RFC3339),
		})
		if err != nil {
			continue
		}
		code := n.send(ctx, http.MethodPost, n.cfg.WebhookURL, body)
		if code == "" {
			state.notified = current.status
		}
		n.record(id, code)
	}
}

// observe reduces the rows to one status per row id, the worst of its rows
// (fail over warn over ok). A skipped row that is not applicable or not
// configured counts as ok. A row that could not be observed (unavailable, or
// root-only) is left out of the first map, so a failed probe never reads as a
// recovery, but its id is in the second, so it is not read as absent either.
func observe(rows []doctor.Result) (map[string]observation, map[string]bool) {
	out := make(map[string]observation)
	present := make(map[string]bool)
	for _, row := range rows {
		present[row.ID] = true
		status := row.Status
		switch status {
		case doctor.StatusOK, doctor.StatusWarn, doctor.StatusFail:
		case doctor.StatusSkipped:
			if row.Code != doctor.CodeNotApplicable && row.Code != doctor.CodeNotConfigured {
				continue
			}
			status = doctor.StatusOK
		default:
			continue
		}
		if previous, found := out[row.ID]; !found || severity(status) > severity(previous.status) {
			out[row.ID] = observation{status: status}
		}
	}
	return out, present
}

func severity(status doctor.Status) int {
	switch status {
	case doctor.StatusFail:
		return 2
	case doctor.StatusWarn:
		return 1
	}
	return 0
}
