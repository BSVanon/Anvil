package sidecar

import (
	"fmt"
	"net/http"
	"strings"
)

// EnvelopeSubscribed lets the envelope store skip all event work, closures
// included, while no side-car is granted envelope.stored.
func (j *Journal) EnvelopeSubscribed() bool {
	return j.subscription(envelopeStored) != nil
}

func (j *Journal) RecordEnvelope(topic, signer string, private bool, hash func() string) {
	if sub := j.subscription(envelopeStored); sub != nil {
		j.enqueue(sub, struct {
			Topic   string `json:"topic"`
			Hash    string `json:"hash"`
			Signer  string `json:"signer"`
			Private bool   `json:"private"`
		}{topic, hash(), signer, private})
	}
}

func (j *Journal) RecordMessage(recipient, messageID string) {
	if sub := j.subscription(messageReceived); sub != nil {
		j.enqueue(sub, struct {
			Recipient string `json:"recipient"`
			MessageID string `json:"message_id"`
		}{recipient, messageID})
	}
}

func (j *Journal) RecordWatch(address, txid, spentBy string) {
	if sub := j.subscription(watchTx); sub != nil {
		if spentBy != "" {
			txid = spentBy
		}
		j.enqueue(sub, struct {
			Address string `json:"address"`
			Txid    string `json:"txid"`
		}{address, txid})
	}
}

// maxEventOutputs caps the output list of one overlay event.
const maxEventOutputs = 1000

// RecordOverlay takes ownership of the newly committed output index slice.
// A list over maxEventOutputs is cut and flagged "truncated".
func (j *Journal) RecordOverlay(topic string, txid fmt.Stringer, outputs []uint32) {
	if sub := j.subscription(overlayAdmitted); sub != nil && len(outputs) > 0 {
		cut := len(outputs) > maxEventOutputs
		if cut {
			outputs = outputs[:maxEventOutputs]
		}
		j.enqueue(sub, struct {
			Topic     string   `json:"topic"`
			Txid      string   `json:"txid"`
			Outputs   []uint32 `json:"outputs"`
			Truncated bool     `json:"truncated,omitempty"`
		}{topic, txid.String(), outputs, cut})
	}
}

func (j *Journal) RecordPayment(r *http.Request, sats int, txid string) {
	if sub := j.subscription(paymentReceived); sub != nil {
		// A registered route can include path values. Record its pattern so
		// caller-supplied values and queries stay outside the journal.
		route := r.Pattern
		if _, path, ok := strings.Cut(route, " "); ok {
			route = path
		}
		// Payments on a side-car's own /svc/ route are not reported: the
		// side-car sees them on its forwarded request, and the feed stays
		// about the node's own paid routes.
		if route == "" || strings.HasPrefix(r.URL.Path, "/svc/") {
			return
		}
		j.enqueue(sub, struct {
			Route string `json:"route"`
			Sats  int    `json:"sats"`
			Txid  string `json:"txid"`
		}{route, sats, txid})
	}
}

func (j *Journal) RecordTip(height uint32, hash fmt.Stringer) {
	if sub := j.subscription(chainTip); sub != nil {
		j.enqueue(sub, struct {
			Height uint32 `json:"height"`
			Hash   string `json:"hash"`
		}{height, hash.String()})
	}
}

func (j *Journal) RecordReorg(height uint32, hash fmt.Stringer, depth int) {
	if sub := j.subscription(chainReorg); sub != nil {
		j.enqueue(sub, struct {
			Height uint32 `json:"height"`
			Hash   string `json:"hash"`
			Depth  int    `json:"depth"`
		}{height, hash.String(), depth})
	}
}
