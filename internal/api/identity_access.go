package api

import (
	"strings"
	"sync/atomic"

	"github.com/BSVanon/Anvil/internal/config"
)

type identityAccess struct {
	mode   string
	listed map[string]struct{}
}

type identityAccessSlot struct {
	p atomic.Pointer[identityAccess]
}

func (slot *identityAccessSlot) set(mode, defaultMode string, identities []string) {
	mode = strings.ToLower(strings.TrimSpace(mode))
	switch mode {
	case config.AllowOperator, config.AllowListed, config.AllowOpen:
	default:
		mode = defaultMode
	}
	policy := &identityAccess{mode: mode, listed: make(map[string]struct{}, len(identities))}
	for _, id := range identities {
		policy.listed[strings.ToLower(strings.TrimSpace(id))] = struct{}{}
	}
	slot.p.Store(policy)
}

func (p *identityAccess) effectiveMode(defaultMode string) string {
	if p == nil {
		return defaultMode
	}
	return p.mode
}

// admitsCustomers reports whether any caller outside the operator can use the route.
func (p *identityAccess) admitsCustomers(defaultMode string) bool {
	mode := p.effectiveMode(defaultMode)
	return mode == config.AllowOpen || (mode == config.AllowListed && len(p.listed) > 0)
}

// admission reports whether the caller is allowed and whether they are the
// operator, using one snapshot of the operator keys for both decisions.
func (p *identityAccess) admission(owner string, admin *adminState, defaultMode string) (allowed, operator bool) {
	if admin.hasKey(owner) {
		return true, true
	}
	switch p.effectiveMode(defaultMode) {
	case config.AllowOpen:
		return true, false
	case config.AllowListed:
		_, ok := p.listed[owner]
		return ok, false
	default:
		return false, false
	}
}
