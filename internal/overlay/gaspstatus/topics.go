package gaspstatus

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
}

// HeaderValue returns the readiness of all topics the service indexes, or an
// empty string when the service has no known binding.
func (r *LookupReadiness) HeaderValue(service string) string {
	if r == nil || len(r.ServiceTopics[service]) == 0 {
		return ""
	}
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
	return "true"
}
