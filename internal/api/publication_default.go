package api

import "github.com/BSVanon/Anvil/internal/gossip"

// serverPublicationPolicy returns the configured provider, or, for an embedder
// that supplies none, the open-node default. The default reads the server's
// current gossip manager at each call, as public routes did before the provider
// existed, so a manager attached after construction governs it. The returned
// bind function attaches the constructed server.
func serverPublicationPolicy(cfg ServerConfig) (gossip.PublicationPolicy, func(*Server)) {
	if cfg.PublicationPolicy != nil {
		return cfg.PublicationPolicy, func(*Server) {}
	}
	var server *Server
	policy := gossip.NewPublicationPolicy(gossip.PublicationPolicyConfig{
		ManagerSource: func() *gossip.Manager {
			if server == nil {
				return cfg.GossipMgr
			}
			return server.gossipMgr
		},
		LocalIdentity: cfg.IdentityPub,
	})
	return policy, func(s *Server) { server = s }
}
