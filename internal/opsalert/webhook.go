package opsalert

import (
	"context"
	"encoding/json"
	"net/http"
	"sort"
	"strings"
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

// rowState is what the webhook knows about one alert subject.
type rowState struct {
	subject
	notified    doctor.Status // the last delivered status or the initial baseline
	epoch       uint64        // the last delivered epoch
	lastAttempt time.Time     // the last POST attempt, successful or not
}

type subject struct {
	id, key string
}

func (s subject) stateKey() string {
	if s.key == "" {
		return s.id
	}
	return s.id + "#" + s.key
}

type observation struct {
	subject
	status doctor.Status
	epoch  uint64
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
	n.evalMu.Lock()
	defer n.evalMu.Unlock()
	rows, ok := n.collect(ctx)
	if !ok {
		return
	}
	n.evaluate(ctx, rows)
}

// EvaluateNow attempts delivery for a producer's newly published row using
// the timer's receipts and rate limits. Other rows keep their current state.
func (n *Notifier) EvaluateNow(ctx context.Context, row doctor.Result) {
	n.EvaluateCurrent(ctx, func() doctor.Result { return row })
}

// EvaluateCurrent reads a producer row after any ongoing evaluation finishes.
func (n *Notifier) EvaluateCurrent(ctx context.Context, current func() doctor.Result) {
	if !n.Enabled() {
		return
	}
	n.evalMu.Lock()
	defer n.evalMu.Unlock()
	seen, _ := observe([]doctor.Result{current()})
	n.sendObservations(ctx, seen, false)
}

// evaluate takes the rows of one completed doctor collection and posts for each
// subject whose status differs from what the operator last received, or whose
// non-ok epoch advanced. Unkeyed rows start at ok. A keyed row with a store
// starts from its durable record, or with no delivery if the read found none.
// After a POST attempt a row waits the minimum interval;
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
	seen, present := observe(rows)
	for id, state := range n.rows {
		if present[id] {
			continue
		}
		if state.notified != "" && state.notified != doctor.StatusOK {
			seen[id] = observation{subject: state.subject, status: doctor.StatusOK, epoch: state.epoch}
		} else {
			n.settled(id) // nothing was delivered for it, so nothing is pending
		}
	}
	n.recoverReceipts(seen, present)
	n.sendObservations(ctx, seen, true)
}

func (n *Notifier) sendObservations(ctx context.Context, seen map[string]observation, full bool) {
	now := n.now()
	ids := make([]string, 0, len(seen))
	for id := range seen {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	if full && n.resumeID != "" {
		start := sort.SearchStrings(ids, n.resumeID)
		if start < len(ids) {
			ids = append(ids[start:], ids[:start]...)
		}
		n.resumeID = ""
	}
	posts := 0
	for _, id := range ids {
		current := seen[id]
		state := n.rows[id]
		if state == nil {
			state = n.initialState(current.subject)
			n.rows[id] = state
		}
		if state.notified == "" && current.status == doctor.StatusOK && current.key != "" &&
			(current.id == doctor.WatchSiteConfigID || current.id == doctor.WatchSiteBytesID) {
			state.notified, state.epoch = doctor.StatusOK, current.epoch
		}
		if current.status == state.notified && (current.status == doctor.StatusOK || current.epoch <= state.epoch) {
			n.settled(id)
			continue
		}
		if !state.lastAttempt.IsZero() && now.Sub(state.lastAttempt) < n.cfg.MinInterval {
			continue
		}
		if posts == maxPostsPerPass {
			n.resumeID = id
			return
		}
		if ctx.Err() != nil {
			return
		}
		posts++
		state.lastAttempt = now
		body, err := json.Marshal(alertBody{
			Node: n.cfg.NodeName, Label: n.cfg.Label, Row: current.id, Status: string(current.status),
			Summary: summaryFor(current.status), At: now.UTC().Format(time.RFC3339),
		})
		if err != nil {
			continue
		}
		code := n.send(ctx, http.MethodPost, n.cfg.WebhookURL, body)
		if code == "" {
			state.notified, state.epoch = current.status, current.epoch
			if n.store != nil && current.key != "" {
				if err := n.store.MarkDelivered(current.id, current.key, current.status, current.epoch); err != nil {
					n.logf("ops: alert webhook delivery_unwritten")
				}
			}
		}
		n.record(id, code)
	}
}

// recoverReceipts covers subjects that disappeared before the delivery loop
// visited them. A live rowState already reflects any POSTs made in this run.
func (n *Notifier) recoverReceipts(seen map[string]observation, present map[string]bool) {
	store, ok := n.store.(DeliveryReceiptLister)
	if !ok {
		return
	}
	for _, rec := range store.DeliveryReceipts("") {
		if rec.ID == "" || strings.HasPrefix(rec.ID, opsRowPrefix) || rec.Key == "" ||
			(rec.Status != doctor.StatusWarn && rec.Status != doctor.StatusFail) {
			continue
		}
		s := subject{id: rec.ID, key: rec.Key}
		id := s.stateKey()
		state := n.rows[id]
		if present[id] || (state != nil && state.notified != "") {
			continue
		}
		if state == nil {
			state = &rowState{subject: s}
			n.rows[id] = state
		}
		state.notified, state.epoch = rec.Status, rec.Epoch
		seen[id] = observation{subject: s, status: doctor.StatusOK, epoch: rec.Epoch}
	}
}

func (n *Notifier) initialState(s subject) *rowState {
	state := &rowState{subject: s, notified: doctor.StatusOK}
	if n.store != nil && s.key != "" {
		state.notified = ""
		if status, epoch, ok := n.store.Delivered(s.id, s.key); ok {
			state.notified, state.epoch = status, epoch
		}
	}
	return state
}

// observe reduces the rows to one status per subject, the worst of its rows
// (fail over warn over ok). A skipped row that is not applicable or not
// configured counts as ok. A row that could not be observed (unavailable, or
// root-only) is left out of the first map, so a failed probe never reads as a
// recovery, but its key is in the second, so it is not read as absent either.
func observe(rows []doctor.Result) (map[string]observation, map[string]bool) {
	out := make(map[string]observation)
	present := make(map[string]bool)
	for _, row := range rows {
		key, _ := row.Fields["alert_key"].(string)
		s := subject{id: row.ID, key: key}
		id := s.stateKey()
		present[id] = true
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
		var epoch uint64
		if key != "" {
			epoch = row.AlertEpoch()
		}
		if previous, found := out[id]; !found || severity(status) > severity(previous.status) ||
			(status == previous.status && epoch > previous.epoch) {
			out[id] = observation{subject: s, status: status, epoch: epoch}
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
