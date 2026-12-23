package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/BSVanon/Anvil/internal/netguard"
	"github.com/BSVanon/Anvil/internal/nodepost"
	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/overlay"
	admintoken "github.com/bsv-blockchain/go-sdk/overlay/admin-token"
	"github.com/bsv-blockchain/go-sdk/overlay/lookup"
	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
)

const admissionTracker = "https://tracker.invalid"

type admissionAdvert struct {
	protocol overlay.Protocol
	name     string
}

// admissionBEEF is the Atomic BEEF of one transaction with an advert output
// for each item, in order, and its txid. No item makes a withdrawal-shaped
// transaction: one output that is not an advert.
func admissionBEEF(t *testing.T, items ...admissionAdvert) ([]byte, *chainhash.Hash) {
	t.Helper()
	w := newFederationTestWallet(t)
	tx := transaction.NewTransaction()
	for _, item := range items {
		lock, err := admintoken.NewOverlayAdminToken(w).Lock(t.Context(), item.protocol, "https://node.invalid", item.name)
		if err != nil {
			t.Fatal(err)
		}
		tx.AddOutput(&transaction.TransactionOutput{LockingScript: lock, Satoshis: 1})
	}
	if len(items) == 0 {
		tx.AddOutput(&transaction.TransactionOutput{LockingScript: script.NewFromBytes([]byte{script.OpTRUE}), Satoshis: 1})
	}
	beef, err := transaction.NewBeefFromTransaction(tx)
	if err != nil {
		t.Fatal(err)
	}
	body, err := beef.AtomicBytes(tx.TxID())
	if err != nil {
		t.Fatal(err)
	}
	return body, tx.TxID()
}

// admissionTrackerFake answers /submit with submit (status 200) and /lookup
// from lookupAnswer, counting and recording the lookup questions.
type admissionTrackerFake struct {
	submit       string
	lookupStatus int
	lookupAnswer func(*lookup.LookupQuestion) *lookup.LookupAnswer
	lookups      atomic.Int32
	questions    []lookup.LookupQuestion
	topics       []string
}

func (f *admissionTrackerFake) install(t *testing.T) {
	t.Helper()
	netguard.SetRoundTripperForTest(t, publicationRoundTripper(func(r *http.Request) (*http.Response, error) {
		reply := func(status int, contentType, body string) (*http.Response, error) {
			h := make(http.Header)
			h.Set("Content-Type", contentType)
			return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body)), ContentLength: int64(len(body)), Header: h, Request: r}, nil
		}
		switch r.URL.Path {
		case "/submit":
			f.topics = append(f.topics, r.Header.Get("X-Topics"))
			return reply(http.StatusOK, "application/json", f.submit)
		case "/lookup":
			f.lookups.Add(1)
			var q lookup.LookupQuestion
			if err := json.NewDecoder(r.Body).Decode(&q); err != nil {
				t.Fatalf("lookup question: %v", err)
			}
			f.questions = append(f.questions, q)
			if f.lookupStatus != 0 && f.lookupStatus != http.StatusOK {
				return reply(f.lookupStatus, "text/plain", "raw tracker failure text")
			}
			answer := &lookup.LookupAnswer{Type: lookup.AnswerTypeOutputList}
			if f.lookupAnswer != nil {
				answer = f.lookupAnswer(&q)
			}
			raw, _ := json.Marshal(answer)
			return reply(http.StatusOK, "application/json", string(raw))
		}
		t.Fatalf("unexpected tracker request %s", r.URL)
		return nil, nil
	}))
}

func admissionDeliver(t *testing.T, f *admissionTrackerFake, beef []byte, topics ...string) error {
	t.Helper()
	f.install(t)
	return publishAdvertisementToTracker(context.Background(), overlay.TaggedBEEF{Beef: beef, Topics: topics}, admissionTracker)
}

// listing is a lookup answer naming output index of the transaction beef.
func listing(beef []byte, index uint32) func(*lookup.LookupQuestion) *lookup.LookupAnswer {
	return func(*lookup.LookupQuestion) *lookup.LookupAnswer {
		return &lookup.LookupAnswer{Type: lookup.AnswerTypeOutputList, Outputs: []*lookup.OutputListItem{{Beef: beef, OutputIndex: index}}}
	}
}

func TestDeliveryCountsWhenSTEAKAdmitsTheOutput(t *testing.T) {
	beef, _ := admissionBEEF(t, admissionAdvert{overlay.ProtocolSHIP, "tm_a"}, admissionAdvert{overlay.ProtocolSHIP, "tm_b"})
	f := &admissionTrackerFake{submit: `{"tm_ship":{"outputsToAdmit":[0,1]}}`}
	if err := admissionDeliver(t, f, beef, "tm_ship"); err != nil {
		t.Fatal(err)
	}
	if f.lookups.Load() != 0 {
		t.Fatalf("an admitting STEAK needed %d lookups", f.lookups.Load())
	}
}

func TestDeliveryDoesNotCountEmptyOrMissingSTEAKTopic(t *testing.T) {
	beef, _ := admissionBEEF(t, admissionAdvert{overlay.ProtocolSHIP, "tm_a"})
	for name, body := range map[string]string{
		"empty object":  `{}`,
		"other topic":   `{"tm_slap":{"outputsToAdmit":[0]}}`,
		"null entry":    `{"tm_ship":null}`,
		"empty reply":   ``,
		"wrong output":  `{"tm_ship":{"outputsToAdmit":[7]}}`,
		"not an object": `[1]`,
	} {
		f := &admissionTrackerFake{submit: body}
		err := admissionDeliver(t, f, beef, "tm_ship")
		if !errors.Is(err, nodepost.ErrNotAdmitted) {
			t.Errorf("%s: err = %v, want ErrNotAdmitted", name, err)
		}
		if strings.Contains(name, "wrong") && f.lookups.Load() != 1 {
			t.Errorf("%s: %d lookups, want 1", name, f.lookups.Load())
		}
		if (name == "empty object" || name == "other topic" || name == "null entry") && f.lookups.Load() != 0 {
			t.Errorf("%s: a missing topic asked %d lookups", name, f.lookups.Load())
		}
	}
}

func TestDeliveryEmptyEntryCountsWhenLookupListsTheOutpoint(t *testing.T) {
	beef, _ := admissionBEEF(t, admissionAdvert{overlay.ProtocolSHIP, "tm_a"}, admissionAdvert{overlay.ProtocolSHIP, "tm_b"})
	f := &admissionTrackerFake{submit: `{"tm_ship":{}}`, lookupAnswer: func(*lookup.LookupQuestion) *lookup.LookupAnswer {
		return &lookup.LookupAnswer{Type: lookup.AnswerTypeOutputList, Outputs: []*lookup.OutputListItem{{Beef: beef, OutputIndex: 0}, {Beef: beef, OutputIndex: 1}}}
	}}
	if err := admissionDeliver(t, f, beef, "tm_ship"); err != nil {
		t.Fatal(err)
	}
	if f.lookups.Load() != 1 {
		t.Fatalf("%d lookups for one entry, want 1", f.lookups.Load())
	}
	q := f.questions[0]
	var query struct {
		Domain      string   `json:"domain"`
		IdentityKey string   `json:"identityKey"`
		Topics      []string `json:"topics"`
	}
	if err := json.Unmarshal(q.Query, &query); err != nil {
		t.Fatal(err)
	}
	if q.Service != "ls_ship" || query.Domain != "https://node.invalid" || len(query.IdentityKey) != 66 || !reflect.DeepEqual(query.Topics, []string{"tm_a", "tm_b"}) {
		t.Fatalf("lookup question = %s %s", q.Service, q.Query)
	}
}

func TestDeliveryEmptyEntryDoesNotCountOnAnyOtherLookupOutcome(t *testing.T) {
	beef, _ := admissionBEEF(t, admissionAdvert{overlay.ProtocolSHIP, "tm_a"}, admissionAdvert{overlay.ProtocolSHIP, "tm_b"})
	other, _ := admissionBEEF(t, admissionAdvert{overlay.ProtocolSHIP, "tm_a"})
	cases := map[string]*admissionTrackerFake{
		"nothing listed":          {submit: `{"tm_ship":{}}`},
		"one output of two":       {submit: `{"tm_ship":{}}`, lookupAnswer: listing(beef, 0)},
		"other transaction":       {submit: `{"tm_ship":{}}`, lookupAnswer: listing(other, 0)},
		"wrong output index":      {submit: `{"tm_ship":{}}`, lookupAnswer: listing(beef, 5)},
		"admitted one, not other": {submit: `{"tm_ship":{"outputsToAdmit":[0]}}`},
		"lookup error":            {submit: `{"tm_ship":{}}`, lookupStatus: http.StatusInternalServerError},
	}
	for name, f := range cases {
		err := admissionDeliver(t, f, beef, "tm_ship")
		if err == nil {
			t.Errorf("%s: counted as delivered", name)
			continue
		}
		if f.lookups.Load() != 1 {
			t.Errorf("%s: %d lookups, want 1", name, f.lookups.Load())
		}
		// No raw tracker text, only a fixed code and the host.
		if strings.Contains(err.Error(), "raw tracker failure text") || !strings.Contains(err.Error(), "tracker.invalid") {
			t.Errorf("%s: error %q leaks tracker text or omits the host", name, err)
		}
		if name == "lookup error" == errors.Is(err, nodepost.ErrNotAdmitted) {
			t.Errorf("%s: ErrNotAdmitted = %v; only a lookup that answered counts as not admitted", name, errors.Is(err, nodepost.ErrNotAdmitted))
		}
	}
}

func TestDeliveryOfAWithdrawalCountsOnA2xx(t *testing.T) {
	beef, _ := admissionBEEF(t)
	for _, body := range []string{``, `{}`, `not json`} {
		f := &admissionTrackerFake{submit: body}
		if err := admissionDeliver(t, f, beef, "tm_ship", "tm_slap"); err != nil {
			t.Errorf("body %q: %v", body, err)
		}
		if f.lookups.Load() != 0 {
			t.Errorf("body %q: a withdrawal asked a lookup", body)
		}
	}
}

func TestDeliveryMalformedSTEAKDoesNotCount(t *testing.T) {
	beef, _ := admissionBEEF(t, admissionAdvert{overlay.ProtocolSHIP, "tm_a"})
	for _, body := range []string{`{"tm_ship":{"outputsToAdmit":"0"}}`, `{"tm_ship":`, `<html>ok</html>`} {
		f := &admissionTrackerFake{submit: body}
		if err := admissionDeliver(t, f, beef, "tm_ship"); !errors.Is(err, nodepost.ErrNotAdmitted) {
			t.Errorf("body %q: err = %v", body, err)
		}
	}
}

// A two-topic advert counts only when every topic is admitted or confirmed:
// the journal tracks one flag per tracker, and the retry sends both topics
// again, when the admitted one comes back as an empty entry and is confirmed
// by lookup, so nothing is lost by refusing the whole delivery.
func TestDeliveryOfAMixedAdvertNeedsEveryTopic(t *testing.T) {
	beef, _ := admissionBEEF(t, admissionAdvert{overlay.ProtocolSHIP, "tm_a"}, admissionAdvert{overlay.ProtocolSLAP, "ls_a"})
	f := &admissionTrackerFake{submit: `{"tm_ship":{"outputsToAdmit":[0]},"tm_slap":{}}`}
	if err := admissionDeliver(t, f, beef, "tm_ship", "tm_slap"); !errors.Is(err, nodepost.ErrNotAdmitted) {
		t.Fatalf("one topic admitted and one refused counted: %v", err)
	}
	if f.lookups.Load() != 1 || f.questions[0].Service != "ls_slap" {
		t.Fatalf("the admitted topic needed no lookup: %d lookups, first %v", f.lookups.Load(), f.questions)
	}
	var query struct {
		Service string `json:"service"`
	}
	if err := json.Unmarshal(f.questions[0].Query, &query); err != nil || query.Service != "ls_a" {
		t.Fatalf("ls_slap query = %s (%v)", f.questions[0].Query, err)
	}
	// Retry: the tracker now has both, answers both empty, and lists both.
	retry := &admissionTrackerFake{submit: `{"tm_ship":{},"tm_slap":{}}`, lookupAnswer: func(q *lookup.LookupQuestion) *lookup.LookupAnswer {
		index := uint32(0)
		if q.Service == "ls_slap" {
			index = 1
		}
		return listing(beef, index)(q)
	}}
	if err := admissionDeliver(t, retry, beef, "tm_ship", "tm_slap"); err != nil || retry.lookups.Load() != 2 {
		t.Fatalf("retry: %v after %d lookups", err, retry.lookups.Load())
	}
	// A STEAK that omits a topic of the advert is not delivered at all.
	missing := &admissionTrackerFake{submit: `{"tm_ship":{"outputsToAdmit":[0]}}`}
	if err := admissionDeliver(t, missing, beef, "tm_ship", "tm_slap"); !errors.Is(err, nodepost.ErrNotAdmitted) {
		t.Fatalf("a missing topic counted: %v", err)
	}
}

func TestDeliverySendsTopicsSortedWithoutMutatingTheInput(t *testing.T) {
	beef, _ := admissionBEEF(t)
	topics := []string{"tm_slap", "tm_ship", "tm_other"}
	f := &admissionTrackerFake{}
	f.install(t)
	if err := publishAdvertisementToTracker(context.Background(), overlay.TaggedBEEF{Beef: beef, Topics: topics}, admissionTracker); err != nil {
		t.Fatal(err)
	}
	if want := `["tm_other","tm_ship","tm_slap"]`; len(f.topics) != 1 || f.topics[0] != want {
		t.Fatalf("X-Topics = %v, want %s", f.topics, want)
	}
	if !reflect.DeepEqual(topics, []string{"tm_slap", "tm_ship", "tm_other"}) {
		t.Fatalf("the caller's topics were reordered: %v", topics)
	}
}

// trackerSteakFor answers a /submit as a tracker that admits every advert
// output of the transaction, for each topic the request names.
func trackerSteakFor(raw []byte, topicsHeader string) string {
	var topics []string
	_ = json.Unmarshal([]byte(topicsHeader), &topics)
	_, outputs, _ := advertOutputs(raw)
	steak := overlay.Steak{}
	for _, topic := range topics {
		entry := &overlay.AdmittanceInstructions{}
		for _, output := range outputs {
			if output.topic == topic {
				entry.OutputsToAdmit = append(entry.OutputsToAdmit, output.index)
			}
		}
		steak[topic] = entry
	}
	body, _ := json.Marshal(steak)
	return string(body)
}

// trackerSteak is trackerSteakFor for the client side of a /submit request.
func trackerSteak(r *http.Request) string {
	body := r.Body
	if r.GetBody != nil {
		if fresh, err := r.GetBody(); err == nil {
			body = fresh
		}
	}
	raw, _ := io.ReadAll(body)
	return trackerSteakFor(raw, r.Header.Get("X-Topics"))
}
