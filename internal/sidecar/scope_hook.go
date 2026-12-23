package sidecar

type scopeHook struct {
	scope string
	fn    func(holders map[string]struct{})
}

// OnScopeHolders calls fn, with no registry lock held, each time the registry's
// entries are replaced (an add, set, remove or reload), with the names of the
// entries that hold scope. Calling it again replaces the hook.
func (r *Registry) OnScopeHolders(scope string, fn func(holders map[string]struct{})) {
	r.scopeHook.Store(&scopeHook{scope, fn})
	if fn != nil {
		fn(holdersOf(scope, r.List()))
	}
}

func holdersOf(scope string, entries []Entry) map[string]struct{} {
	holders := make(map[string]struct{})
	for _, entry := range entries {
		for _, held := range entry.Scopes {
			if held == scope {
				holders[entry.Name] = struct{}{}
			}
		}
	}
	return holders
}

func (r *Registry) notifyScopeHolders(entries []Entry) {
	if hook := r.scopeHook.Load(); hook != nil && hook.fn != nil {
		hook.fn(holdersOf(hook.scope, entries))
	}
}
