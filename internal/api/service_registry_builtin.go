package api

import "encoding/json"

// The services that exist today. A later brick adds its own entry the same
// way, from an init function in its own file: RegisterService(ServiceDef{...}).
func init() {
	RegisterService(ServiceDef{
		Name: "broadcast", Key: "arc.enabled", Public: true,
		Summary: "POST /broadcast: validate and forward a transaction",
		On:      func(e *FeatureEnv) bool { return e.Srv.broadcaster != nil },
		Detail: func(e *FeatureEnv) map[string]any {
			return map[string]any{"access": "POST /broadcast", "payment": e.Srv.routePayment("/broadcast")}
		},
	})
	RegisterService(ServiceDef{
		Name: "data_feeds", Public: true,
		Summary: "published signed-envelope topics, GET /data",
		On:      func(e *FeatureEnv) bool { return e.Srv.envelopeStore != nil },
		Detail: func(e *FeatureEnv) map[string]any {
			return map[string]any{"topics": len(e.Srv.publicTopics()), "access": "GET /data?topic=<name>", "payment": e.Srv.routePayment("/data")}
		},
	})
	RegisterService(ServiceDef{
		Name: "overlay_topics", Key: "overlay.enabled", Public: true,
		Summary: "overlay hosting: topic admission and lookup",
		On:      func(e *FeatureEnv) bool { return e.Srv.admin != nil && e.Srv.admin.cfg.TopicsEnabled },
		Detail: func(e *FeatureEnv) map[string]any {
			return map[string]any{"lookup": "/overlay/lookup", "payment": e.Srv.routePayment("/overlay/lookup")}
		},
	})
	RegisterService(ServiceDef{
		Name: "messagebox", Public: true,
		Summary: "BRC-33/34 messagebox",
		On:      func(e *FeatureEnv) bool { return e.Srv.msgStore != nil },
		Detail: func(e *FeatureEnv) map[string]any {
			auth := "operator_token"
			if e.Srv.messageboxBRC31 {
				auth = "brc31"
			}
			return map[string]any{"auth": auth, "send": "POST /sendMessage", "quote": "GET /permissions/quote", "payment": "free"}
		},
	})
	RegisterService(ServiceDef{
		Name: "content", Key: "content.serve", Public: true,
		Summary: "GET /content: on-chain content (mode all, scoped or off)",
		On:      func(e *FeatureEnv) bool { return e.Srv.contentMode() != "off" },
		Detail:  func(e *FeatureEnv) map[string]any { return map[string]any{"mode": e.Srv.contentMode()} },
	})
	RegisterService(ServiceDef{
		Name: "mempool_watch", Key: "mempool.enabled", Public: true,
		Summary: "address watching: /mempool/watch",
		On:      func(e *FeatureEnv) bool { return e.Srv.watcher != nil },
	})
	RegisterService(ServiceDef{
		Name: "payments", Key: "api.payment_satoshis", Public: true,
		Summary: "payment for the node's own services",
		On:      func(e *FeatureEnv) bool { return e.Srv.paymentGate != nil },
		Detail: func(e *FeatureEnv) map[string]any {
			return map[string]any{"methods": e.Srv.paymentMethods(), "discovery": "/.well-known/x402"}
		},
	})

	// Operator-only switches: never listed in the public manifest.
	RegisterService(ServiceDef{
		Name: "closed_mesh", Key: "mesh.allowed_peers",
		Summary:   "only allowed peers may connect",
		Available: (*FeatureEnv).HasSettings,
		On: func(e *FeatureEnv) bool {
			closed, _ := e.Srv.runtimeMeshClosure()
			return closed
		},
	})
	RegisterService(ServiceDef{
		Name: "unlisted", Key: "mesh.unlisted",
		Summary:   "kept out of public mesh discovery views",
		Available: (*FeatureEnv).HasSettings,
		On:        func(e *FeatureEnv) bool { return e.Bool("mesh.unlisted") },
	})
	RegisterService(ServiceDef{
		Name: "private_homes", Key: "messaging.private_homes",
		Summary:   "messagebox private homes",
		Available: (*FeatureEnv).HasSettings,
		On:        func(e *FeatureEnv) bool { return e.Bool("messaging.private_homes") },
	})
	RegisterService(ServiceDef{
		Name: "trust_proxy", Key: "api.trust_proxy",
		Summary:   "client address read from the reverse proxy's forwarding header",
		Available: (*FeatureEnv).HasSettings,
		On:        func(e *FeatureEnv) bool { return e.Bool("api.trust_proxy") },
	})
	// Automatic upgrades are set with `anvil upgrade` and PATCH /admin/upgrade,
	// not a config key, so the line has no key.
	RegisterService(ServiceDef{
		Name:      "automatic_upgrades",
		Summary:   "signed upgrades install on a timer",
		Available: func(e *FeatureEnv) bool { _, ok := e.Srv.automaticUpgradesOn(); return ok },
		On:        func(e *FeatureEnv) bool { on, _ := e.Srv.automaticUpgradesOn(); return on },
	})
}

// routePayment is "free" or "HTTP-402" for a route, from the live gate.
func (s *Server) routePayment(path string) string {
	if s.paymentGate != nil && s.paymentGate.priceForPath(path) > 0 {
		return "HTTP-402"
	}
	return "free"
}

// contentMode is the [content] serve mode in force; "all" when no policy is set.
func (s *Server) contentMode() string {
	if s.contentServer != nil {
		if mode, ok := s.contentServer.ServeStatus()["serve"].(string); ok {
			return mode
		}
	}
	return "all"
}

// automaticUpgradesOn reads the root-side desired state through the same
// status call GET /admin/upgrade uses. ok is false when it cannot be read.
func (s *Server) automaticUpgradesOn() (on, ok bool) {
	if s.admin == nil || s.admin.cfg.UpgradeStatus == nil {
		return false, false
	}
	status, err := s.admin.cfg.UpgradeStatus()
	if err != nil {
		return false, false
	}
	raw, err := json.Marshal(status)
	if err != nil {
		return false, false
	}
	var parsed struct {
		Desired *struct {
			Enabled bool `json:"enabled"`
		} `json:"desired"`
	}
	if json.Unmarshal(raw, &parsed) != nil || parsed.Desired == nil {
		return false, false
	}
	return parsed.Desired.Enabled, true
}
