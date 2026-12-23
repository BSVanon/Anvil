package certgate

// watchOutpoint registers outpoint with the spend watcher and records the
// outcome, for Readiness.
func (g *Gate) watchOutpoint(outpoint string) error {
	err := g.watch.Watch(outpoint, watchOwner)
	g.watchFailed.Store(err != nil)
	return err
}

// Readiness is what the gate's revocation sources can do now.
type Readiness struct {
	// SpendWatcher: a spend verifier is installed, so a watched spend can
	// revoke, and the latest spend-watch registration succeeded.
	SpendWatcher bool
	// Provider: the latest revocation check reached a provider (true before
	// any check is made).
	Provider bool
	// ProviderNeeded: revocation_check is strict, so a failed check refuses
	// the admission instead of admitting it unchecked.
	ProviderNeeded bool
}

// Ready reports whether the gate can admit as its revocation_check needs.
func (r Readiness) Ready() bool { return r.SpendWatcher && (r.Provider || !r.ProviderNeeded) }

// Readiness reports the gate's revocation sources, for doctor.
func (g *Gate) Readiness() Readiness {
	g.mu.Lock()
	verifier := g.verifySpend != nil
	g.mu.Unlock()
	return Readiness{
		SpendWatcher: verifier && !g.watchFailed.Load(), Provider: !g.checkFailed.Load(), ProviderNeeded: g.strict,
	}
}
