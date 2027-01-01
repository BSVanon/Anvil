package v3engine

import "github.com/BSVanon/Anvil/internal/overlay/lookupguard"

func (c countingLookup) LookupHydration() (string, bool) {
	return lookupguard.HydrationFor(c.inner)
}

func (c countingLookup) LookupPageCheck() lookupguard.PageCheck {
	return lookupguard.PageCheckFor(c.inner)
}

func (l detachedLookup) LookupHydration() (string, bool) {
	return lookupguard.HydrationFor(l.inner)
}

func (l detachedLookup) LookupPageCheck() lookupguard.PageCheck {
	return lookupguard.PageCheckFor(l.inner)
}
