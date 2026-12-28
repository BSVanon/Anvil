package gossip

import (
	"context"
	"encoding/hex"
	"errors"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/bsv-blockchain/go-sdk/wallet"

	"github.com/BSVanon/Anvil/internal/netguard"
)

const (
	censusProtocolName = "anvil census"
	censusKeyID        = "census"
	maxPrivatePeers    = 128
)

type censusState struct {
	enabled  bool
	peerTags map[string]string
	now      func() time.Time
	mu       sync.Mutex
	date     string
	wg       sync.WaitGroup
}

type censusWallet interface {
	CreateHMAC(context.Context, wallet.CreateHMACArgs, string) (*wallet.CreateHMACResult, error)
}

func newCensusState(enabled bool, now func() time.Time) censusState {
	if now == nil {
		now = time.Now
	}
	return censusState{enabled: enabled, peerTags: make(map[string]string), now: now}
}

// ValidCensusTag reports whether tag has the canonical anonymous census shape.
// It is shared by the gossip receiver and the public API heartbeat reader.
func ValidCensusTag(tag string) bool {
	if len(tag) != 32 || tag != strings.ToLower(tag) {
		return false
	}
	_, err := hex.DecodeString(tag)
	return err == nil
}

func createCensusTag(ctx context.Context, w censusWallet, now time.Time) (string, error) {
	result, err := w.CreateHMAC(ctx, wallet.CreateHMACArgs{
		EncryptionArgs: wallet.EncryptionArgs{
			ProtocolID:   wallet.Protocol{SecurityLevel: 0, Protocol: censusProtocolName},
			KeyID:        censusKeyID,
			Counterparty: wallet.Counterparty{Type: wallet.CounterpartyTypeSelf},
		},
		Data: wallet.BytesList([]byte(now.UTC().Format(time.DateOnly))),
	}, "anvil")
	if err != nil {
		return "", err
	}
	if result == nil {
		return "", errors.New("wallet returned no census HMAC")
	}
	return hex.EncodeToString(result.HMAC[:16]), nil
}

func (m *Manager) emitsPrivateCensus() bool {
	return m != nil && m.census.enabled && m.wallet != nil && m.unlisted
}

func (m *Manager) currentCensusTag() string {
	if !m.emitsPrivateCensus() {
		return ""
	}
	ctx, cancel := context.WithTimeout(m.lifecycleCtx, 5*time.Second)
	defer cancel()
	tag, err := createCensusTag(ctx, m.wallet, m.census.now())
	if err != nil {
		m.logger.Warn("private census tag unavailable", "error_class", netguard.ErrorClass(err))
		return ""
	}
	return tag
}

func (m *Manager) setPeerCensus(identity, tag string) {
	identity = normalizeIdentity(identity)
	m.mu.Lock()
	defer m.mu.Unlock()
	peer := m.peers[identity]
	if peer == nil || !admittedPrimaryLocked(identity, peer) || !ValidCensusTag(tag) {
		delete(m.census.peerTags, identity)
		return
	}
	m.census.peerTags[identity] = tag
}

func (m *Manager) setPeerPrivacyAnnouncement(identity string, unlisted bool, census string) {
	m.setPeerUnlisted(identity, unlisted)
	m.setPeerCensus(identity, census)
}

// PrivateCensusPeers returns the anonymous tags safe to put in this node's
// public heartbeat. Identity, endpoint, class, and all other peer metadata stay
// behind PublicPeerView; callers receive tags only.
func (m *Manager) PrivateCensusPeers() []string {
	view := m.PublicPeerView()
	if !view.PublishTopology {
		return nil
	}
	m.mu.RLock()
	tags := make(map[string]struct{})
	for identity, tag := range m.census.peerTags {
		peer := m.peers[identity]
		if peer == nil || !admittedPrimaryLocked(identity, peer) || view.AllowsIdentity(identity) || !ValidCensusTag(tag) {
			continue
		}
		tags[tag] = struct{}{}
	}
	m.mu.RUnlock()
	result := make([]string, 0, len(tags))
	for tag := range tags {
		result = append(result, tag)
	}
	sort.Strings(result)
	if len(result) > maxPrivatePeers {
		result = result[:maxPrivatePeers]
	}
	return result
}

func (m *Manager) startCensusRotation() {
	if !m.emitsPrivateCensus() {
		return
	}
	m.census.mu.Lock()
	m.census.date = m.census.now().UTC().Format(time.DateOnly)
	m.census.mu.Unlock()
	m.census.wg.Add(1)
	go func() {
		defer m.census.wg.Done()
		for {
			now := m.census.now().UTC()
			next := now.Truncate(24 * time.Hour).Add(24 * time.Hour)
			timer := time.NewTimer(next.Sub(now))
			select {
			case <-m.lifecycleCtx.Done():
				if !timer.Stop() {
					<-timer.C
				}
				return
			case <-timer.C:
				m.rotateCensusIfNeeded()
			}
		}
	}()
}

func (m *Manager) rotateCensusIfNeeded() bool {
	date := m.census.now().UTC().Format(time.DateOnly)
	m.census.mu.Lock()
	if date == m.census.date {
		m.census.mu.Unlock()
		return false
	}
	m.census.date = date
	m.census.mu.Unlock()
	for _, target := range m.admittedPeers("") {
		_ = m.sendInterestAnnouncement(target.peer, target.identity)
	}
	return true
}
