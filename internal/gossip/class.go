package gossip

import (
	"crypto/sha256"
	"encoding/binary"
	"math"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	defaultPeerClassRate  = 5.0
	defaultPeerClassBurst = 50
	classIDLabel          = "anvil mesh class v1\x00"
)

// PeerClass configures a named set of authenticated identities.
type PeerClass struct {
	Name           string
	Peers          []string
	ReceiveTopics  []string
	SendTopics     []string
	SendDenyTopics []string
	Exposure       string
	RatePerSec     float64
	RateBurst      int
}

type classRuntime struct {
	name           string
	id             uint64
	receiveTopics  []string
	sendTopics     []string
	sendDenyTopics []string
	exposure       string
	ratePerSec     float64
	rateBurst      int
	accepted       atomic.Int64
	offTopic       atomic.Int64
	throttled      atomic.Int64
}

type classPeerRate struct {
	tokens   float64
	lastSeen time.Time
	refundWindow
}

type classPolicy struct {
	byPeer map[string]*classRuntime
	byName map[string]*classRuntime
	mu     sync.Mutex
	rates  map[string]*classPeerRate
}

func newClassPolicy(classes []PeerClass) *classPolicy {
	if len(classes) == 0 {
		return nil
	}
	policy := &classPolicy{byPeer: make(map[string]*classRuntime), byName: make(map[string]*classRuntime), rates: make(map[string]*classPeerRate)}
	for _, configured := range classes {
		rate := configured.RatePerSec
		if rate <= 0 {
			rate = defaultPeerClassRate
		}
		burst := configured.RateBurst
		if burst <= 0 {
			burst = defaultPeerClassBurst
		}
		runtime := &classRuntime{
			name: configured.Name, id: deriveClassID(configured.Name),
			receiveTopics:  append([]string(nil), configured.ReceiveTopics...),
			sendTopics:     append([]string(nil), configured.SendTopics...),
			sendDenyTopics: append([]string(nil), configured.SendDenyTopics...),
			exposure:       configured.Exposure, ratePerSec: rate, rateBurst: burst,
		}
		if runtime.exposure != "public" {
			runtime.exposure = "private"
		}
		policy.byName[configured.Name] = runtime
		for _, identity := range configured.Peers {
			policy.byPeer[strings.ToLower(strings.TrimSpace(identity))] = runtime
		}
	}
	return policy
}

func deriveClassID(name string) uint64 {
	sum := sha256.Sum256(append([]byte(classIDLabel), name...))
	return binary.BigEndian.Uint64(sum[:8])
}

func (c *classRuntime) classID() uint64 { return c.id }

func (c *classRuntime) classExposure() string { return c.exposure }

func (c *classRuntime) isPublic() bool { return c.exposure == "public" }

func (p *classPolicy) classFor(identity string) (*classRuntime, bool) {
	if p == nil {
		return nil, false
	}
	class, ok := p.byPeer[strings.ToLower(identity)]
	return class, ok
}

func (p *classPolicy) hasPrivateExposure() bool {
	if p == nil {
		return false
	}
	for _, class := range p.byName {
		if !class.isPublic() {
			return true
		}
	}
	return false
}

func (m *Manager) classForIdentity(identity string) (*classRuntime, bool) {
	if m == nil || m.classes == nil {
		return nil, false
	}
	return m.classes.classFor(identity)
}

func (p *classPolicy) receiveTopics(identity string) []string {
	class, ok := p.classFor(identity)
	if !ok {
		return nil
	}
	return append([]string(nil), class.receiveTopics...)
}

func (p *classPolicy) topicAllowed(identity, topic string) bool {
	class, ok := p.classFor(identity)
	if !ok {
		return true
	}
	return topicMatchesPrefixes(class.receiveTopics, topic)
}

func topicMatchesPrefixes(prefixes []string, topic string) bool {
	for _, prefix := range prefixes {
		if strings.HasPrefix(topic, prefix) {
			return true
		}
	}
	return false
}

// classMaySendTopic is policy only. Application send paths remain class-gated.
func classMaySendTopic(class *classRuntime, topic string) bool {
	return class != nil && topicMatchesPrefixes(class.sendTopics, topic) && !topicMatchesPrefixes(class.sendDenyTopics, topic)
}

func classMaySendTopicPrefix(class *classRuntime, requested string) bool {
	if class == nil || topicMatchesPrefixes(class.sendDenyTopics, requested) {
		return false
	}
	for _, allowed := range class.sendTopics {
		if strings.HasPrefix(requested, allowed) || strings.HasPrefix(allowed, requested) {
			return true
		}
	}
	return false
}

// takeFrame debits a class peer's bucket before its application payload is
// parsed. Non-class peers do not have class state and always pass.
func (p *classPolicy) takeFrame(identity string) bool {
	class, ok := p.classFor(identity)
	if !ok {
		return true
	}
	now := time.Now()
	p.mu.Lock()
	identity = strings.ToLower(identity)
	rate := p.rates[identity]
	if rate == nil {
		p.rates[identity] = &classPeerRate{tokens: float64(class.rateBurst) - 1, lastSeen: now}
		p.mu.Unlock()
		return true
	}
	rate.tokens += now.Sub(rate.lastSeen).Seconds() * class.ratePerSec
	if rate.tokens > float64(class.rateBurst) {
		rate.tokens = float64(class.rateBurst)
	}
	rate.lastSeen = now
	if rate.tokens < 1 {
		p.mu.Unlock()
		class.throttled.Add(1)
		return false
	}
	rate.tokens--
	p.mu.Unlock()
	return true
}

// refundFrame gives back one frame taken by takeFrame, capped at the class
// burst and to at most burst refunds per peer per rolling minute (past that the
// charge stands). No class or no rate entry is a no-op; it touches no counter
// or timing.
func (p *classPolicy) refundFrame(identity string) {
	if p == nil {
		return
	}
	class, ok := p.classFor(identity)
	if !ok {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if rate := p.rates[strings.ToLower(identity)]; rate != nil && rate.allow(time.Now(), class.rateBurst) {
		rate.tokens = math.Min(rate.tokens+1, float64(class.rateBurst))
	}
}

func (p *classPolicy) recordAccepted(identity string) {
	if class, ok := p.classFor(identity); ok {
		class.accepted.Add(1)
	}
}

func (p *classPolicy) recordOffTopic(identity string) {
	if class, ok := p.classFor(identity); ok {
		class.offTopic.Add(1)
	}
}

func (p *classPolicy) clearPeer(identity string) {
	if p == nil {
		return
	}
	p.mu.Lock()
	delete(p.rates, strings.ToLower(identity))
	p.mu.Unlock()
}

// ClassStats is the public aggregate for one operator-defined class.
type ClassStats struct {
	Name      string `json:"name"`
	Peers     int    `json:"peers"`
	Accepted  int64  `json:"accepted"`
	OffTopic  int64  `json:"off_topic"`
	Dropped   int64  `json:"dropped"`
	Throttled int64  `json:"throttled"`
}

func (m *Manager) ClassStats() []ClassStats {
	if m == nil || m.classes == nil {
		return nil
	}
	stats := make([]ClassStats, 0, len(m.classes.byName))
	for name, class := range m.classes.byName {
		offTopic, throttled := class.offTopic.Load(), class.throttled.Load()
		stats = append(stats, ClassStats{
			Name: name, Peers: m.classPeerCount(class), Accepted: class.accepted.Load(),
			OffTopic: offTopic, Dropped: offTopic + throttled, Throttled: throttled,
		})
	}
	sort.Slice(stats, func(i, j int) bool { return stats[i].Name < stats[j].Name })
	return stats
}

func (m *Manager) classPeerCount(class *classRuntime) int {
	m.mu.RLock()
	defer m.mu.RUnlock()
	count := 0
	for identity, peer := range m.peers {
		configured, ok := m.classes.classFor(identity)
		if ok && configured == class && admittedPrimaryLocked(identity, peer) {
			count++
		}
	}
	return count
}
