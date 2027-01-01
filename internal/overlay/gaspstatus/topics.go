package gaspstatus

import (
	"net/http"

	"github.com/BSVanon/Anvil/internal/overlay/overlayctx"
	"github.com/BSVanon/Anvil/internal/overlay/topics"
)

const TopicSyncDoneHeader = "X-Overlay-Gasp-Topic-Sync-Done"

// RecordTopicSuccess marks a topic as synced for the lifetime of this tracker.
func (t *Tracker) RecordTopicSuccess(topic string) {
	if t == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	t.topicsDone[topic] = struct{}{}
}

// LookupReadiness binds lookup services to the topics they index. The bindings
// are set at boot and shared by both lookup routes.
type LookupReadiness struct {
	Tracker       *Tracker
	ServiceTopics map[string][]string
	Completion    overlayctx.CompletionClaims
}

// HeaderValue returns the readiness of all topics the service indexes, or an
// empty string when the service has no known binding.
func (r *LookupReadiness) HeaderValue(service string) string {
	if r == nil || len(r.ServiceTopics[service]) == 0 {
		return ""
	}
	claim := overlayctx.BeginCompletionClaim(r.Completion, r.ServiceTopics[service]...)
	t := r.Tracker
	if t == nil {
		return "false"
	}
	t.mu.RLock()
	defer t.mu.RUnlock()
	for _, topic := range r.ServiceTopics[service] {
		if _, done := t.topicsDone[topic]; !done {
			return "false"
		}
	}
	if !claim() {
		return "false"
	}
	return "true"
}

// LookupClaims checks cached readiness and completeness as the status line
// is written, after selection, hydration and encoding have all finished.
type LookupClaims struct {
	http.ResponseWriter
	readiness *LookupReadiness
	global    func() bool
	topic     func() bool
	identity  bool
	written   bool
}

func (r *LookupReadiness) BracketLookup(w http.ResponseWriter) *LookupClaims {
	c := &LookupClaims{ResponseWriter: w, readiness: r}
	if r != nil && r.Completion != nil {
		c.global = r.Completion.BeginCompletionClaim()
	}
	return c
}

func (c *LookupClaims) Select(service string) {
	if c.global != nil {
		c.topic = c.readiness.Completion.BeginCompletionClaim(c.readiness.ServiceTopics[service]...)
		c.identity = service == topics.IdentityLookupServiceName
	}
}

func (c *LookupClaims) Unwrap() http.ResponseWriter { return c.ResponseWriter }

func (c *LookupClaims) WriteHeader(status int) {
	if !c.written {
		c.written = true
		h := c.Header()
		topicCurrent := c.topic == nil || c.topic()
		// Once Select has run (c.topic != nil), only the selected service's
		// claim can lower Initial-Sync-Done: work owed in other topics does not.
		// A response written before selection uses the store-wide claim.
		if name := "X-Overlay-Gasp-Initial-Sync-Done"; h.Get(name) == "true" &&
			(!topicCurrent || (c.topic == nil && c.global != nil && !c.global())) {
			h.Set(name, "false")
		}
		if !topicCurrent {
			for _, name := range []string{TopicSyncDoneHeader, "X-Overlay-Complete"} {
				if c.identity || h.Get(name) == "true" {
					h.Set(name, "false")
				}
			}
		}
	}
	c.ResponseWriter.WriteHeader(status)
}

func (c *LookupClaims) Write(body []byte) (int, error) {
	if !c.written {
		c.WriteHeader(http.StatusOK)
	}
	return c.ResponseWriter.Write(body)
}
