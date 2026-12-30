package logaddr

import "testing"

func TestLogPrivacyNamedPeerFallbackSource(t *testing.T) {
	assertPeerSourceFindings(t, map[string]string{
		"internal/config/config.go": `package config
type OverlayConfig struct { NamedPeers []string; Provider string }`,
		"internal/logaddr/logaddr.go": `package logaddr
func Args(key, addr string) []any { return []any{key, addr} }`,
		"cmd/anvil/main.go": `package main
import ("log/slog"; "net/url"; "strings"; "fixture/internal/config"; "fixture/internal/logaddr")
func sanitizeNamedPeers(peers []string) []string {
	var normalized []string
	for _, peer := range peers {
		normalized = append(normalized, strings.TrimRight(peer, "/"))
	}
	return normalized
}
func gaspLogPeer(peer string) string {
	parsed, err := url.Parse(peer)
	if err != nil { return "" }
	return parsed.Host
}
func logFallback(cfg config.OverlayConfig) {
	for _, peer := range sanitizeNamedPeers(cfg.NamedPeers) {
		slog.Info("fallback", "peer", peer) // want
		slog.Info("fallback", "peer", gaspLogPeer(peer)) // want
		slog.Info("fallback", logaddr.Args("peer", gaspLogPeer(peer))...)
	}
	slog.Info("fallback", "provider", cfg.Provider)
}`,
	})
}

func TestLogPrivacyAdmittedMeshEnvelopeSource(t *testing.T) {
	assertPeerSourceFindings(t, map[string]string{
		"internal/envelope/envelope.go": `package envelope
type Envelope struct { Topic, Pubkey string }`,
		"internal/gossip/manager.go": `package gossip
import "fixture/internal/envelope"
type ManagerConfig struct { OnEnvelope func(*envelope.Envelope) }
func NewManager(ManagerConfig) {}`,
		"cmd/anvil/main.go": `package main
import ("log"; "log/slog"; "sync"; "fixture/internal/envelope"; "fixture/internal/gossip")
func wire() {
	gossip.NewManager(gossip.ManagerConfig{OnEnvelope: func() func(*envelope.Envelope) {
		var first sync.Once
		return func(env *envelope.Envelope) {
			first.Do(func() { log.Printf("first %s", env.Topic) }) // want
			slog.Debug("received", "signer", env.Pubkey[:16]) // want
			slog.Info("received", "count", len(env.Topic))
		}
	}()})
	gossip.NewManager(gossip.ManagerConfig{OnEnvelope: func(env *envelope.Envelope) {
		slog.Debug("topic", "topic", env.Topic) // want
	}})
}
func local(env *envelope.Envelope) { slog.Info("local", "topic", env.Topic) }`,
	})
}
