package gossip

import "github.com/BSVanon/Anvil/internal/envelope"

// PublicationPolicy is the non-optional read-time policy used by public APIs.
// It can use live manager state or the same policy inputs from configuration
// when the mesh runtime is unavailable.
type PublicationPolicy interface {
	PublicPeerView() PublicPeerView
	PublicEnvelopeAllowed(*envelope.Envelope, ...envelope.Origin) bool
	PublicSHIPAllowed(identity string, floor envelope.EgressFloor, retainedOrigin bool) bool
	HeartbeatIdentityFilteringActive() bool
}

// PublicationPolicyConfig supplies the policy inputs that exist even when no
// gossip transport is running. Manager, when present, supplies live peer and
// retained-unlisted state instead. ManagerSource, when set, is read at each call
// in place of Manager, for an owner that can attach its manager later.
type PublicationPolicyConfig struct {
	Manager       *Manager
	ManagerSource func() *Manager
	AllowedPeers  []string
	Classes       []PeerClass
	Unlisted      bool
	LocalIdentity string
}

type configuredPublicationPolicy struct {
	manager       *Manager
	managerSource func() *Manager
	view          PublicPeerView
	localIdentity string
	privateClass  bool
}

// NewPublicationPolicy returns a provider whose configured fallback is always
// available. An empty configuration is the established open-node policy.
func NewPublicationPolicy(cfg PublicationPolicyConfig) PublicationPolicy {
	classes := newClassPolicy(cfg.Classes)
	return &configuredPublicationPolicy{
		manager:       cfg.Manager,
		managerSource: cfg.ManagerSource,
		view: PublicPeerView{
			PublishTopology: !cfg.Unlisted && !configuredAllowlistEnabled(cfg.AllowedPeers),
			hidden:          make(map[string]struct{}),
			classes:         classes,
		},
		localIdentity: normalizeIdentity(cfg.LocalIdentity),
		privateClass:  classes.hasPrivateExposure(),
	}
}

func configuredAllowlistEnabled(peers []string) bool {
	for _, identity := range peers {
		if normalizeIdentity(identity) != "" {
			return true
		}
	}
	return false
}

func (p *configuredPublicationPolicy) runtime() *Manager {
	if p.managerSource != nil {
		return p.managerSource()
	}
	return p.manager
}

func (p *configuredPublicationPolicy) PublicPeerView() PublicPeerView {
	if manager := p.runtime(); manager != nil {
		return manager.PublicPeerView()
	}
	return p.view
}

func (p *configuredPublicationPolicy) PublicEnvelopeAllowed(env *envelope.Envelope, origins ...envelope.Origin) bool {
	if manager := p.runtime(); manager != nil {
		return manager.PublicEnvelopeAllowed(env, origins...)
	}
	if env == nil {
		return false
	}
	if env.Topic != "mesh:heartbeat" {
		return true
	}
	if p.localIdentity != "" && normalizeIdentity(env.Pubkey) == p.localIdentity {
		return true
	}
	if len(origins) > 0 && origins[0].Floor != envelope.EgressPublicOK {
		return false
	}
	return p.view.AllowsIdentity(env.Pubkey)
}

func (p *configuredPublicationPolicy) PublicSHIPAllowed(identity string, floor envelope.EgressFloor, retainedOrigin bool) bool {
	view := p.PublicPeerView()
	if !view.AllowsIdentity(identity) {
		return false
	}
	if retainedOrigin {
		return floor == envelope.EgressPublicOK
	}
	privateClass := p.privateClass
	if manager := p.runtime(); manager != nil {
		privateClass = manager.classes.hasPrivateExposure()
	}
	return view.PublishTopology && !privateClass
}

// HeartbeatIdentityFilteringActive reports whether signer policy can hide a
// heartbeat. Provenance is checked separately by the envelope store.
func (p *configuredPublicationPolicy) HeartbeatIdentityFilteringActive() bool {
	view := p.PublicPeerView()
	privateClass := p.privateClass
	if manager := p.runtime(); manager != nil {
		privateClass = manager.classes.hasPrivateExposure()
	}
	return !view.PublishTopology || privateClass || len(view.hidden) != 0
}
