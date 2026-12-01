package gateway

import (
	"slices"
	"sync/atomic"

	"github.com/BSVanon/Anvil/internal/content"
	"github.com/BSVanon/Anvil/internal/sitesfile"
)

// ErrPinnedUnavailable is deliberately one public outcome for an unknown,
// pending, reorged-away, or otherwise unprovable pin. Callers must not fall
// through to Latest when they receive it.
var ErrPinnedUnavailable = content.ErrCurrentVersionUnavailable

// PinnedVersions applies one site's local selector to current-version reads.
// It never invents a sequence for an outpoint selector: each lookup proves
// membership against the tracker's current history, so a renumbered history
// continues to resolve the selected outpoint.
type PinnedVersions struct {
	Versions Versions
	Origin   string
	Pin      sitesfile.Pin
}

func NewPinnedVersions(versions Versions, origin string, pin sitesfile.Pin) PinnedVersions {
	return PinnedVersions{Versions: versions, Origin: origin, Pin: pin}
}

func (p PinnedVersions) Latest(origin string) (string, error) {
	if p.Pin.Kind == "" || origin != p.Origin {
		return p.Versions.Latest(origin)
	}
	resolved, err := p.pinned()
	if err != nil {
		return "", err
	}
	return resolved.ContentOutpoint, nil
}

func (p PinnedVersions) At(origin string, seq int) (string, error) {
	if seq == -1 {
		return p.Latest(origin)
	}
	return p.Versions.At(origin, seq)
}

// ResolveVersion is the sequence resolver form used by content handlers.
func (p PinnedVersions) ResolveVersion(origin string, seq int) (string, string, bool, error) {
	if p.Pin.Kind != "" && origin == p.Origin && seq == -1 {
		resolved, err := p.pinned()
		if err != nil {
			return "", "", false, err
		}
		return resolved.Outpoint, resolved.ContentOutpoint, resolved.Pending, nil
	}
	r, ok := p.Versions.(content.VersionResolver)
	if !ok {
		return "", "", false, content.ErrNotTracked
	}
	return r.ResolveVersion(origin, seq)
}

// ResolveVersionAt preserves explicit history requests but treats -1 for the
// selected origin as the same pinned current version used by root serving.
func (p PinnedVersions) ResolveVersionAt(locator string, seq int) (content.VersionLocation, error) {
	if p.Pin.Kind != "" && seq == -1 && p.includes(locator) {
		return p.pinned()
	}
	r, ok := p.Versions.(content.VersionResolver)
	if !ok {
		return content.VersionLocation{}, content.ErrNotTracked
	}
	return r.ResolveVersionAt(locator, seq)
}

func (p PinnedVersions) includes(locator string) bool {
	if locator == p.Origin {
		return true
	}
	h, ok := p.Versions.(versionHistory)
	return ok && slices.Contains(h.History(p.Origin), locator)
}

func (p PinnedVersions) pinned() (content.VersionLocation, error) {
	r, ok := p.Versions.(content.VersionResolver)
	if !ok || p.Origin == "" {
		return content.VersionLocation{}, ErrPinnedUnavailable
	}
	seq := p.Pin.Sequence
	if p.Pin.Kind == "pin-outpoint" {
		h, ok := p.Versions.(versionHistory)
		if !ok {
			return content.VersionLocation{}, ErrPinnedUnavailable
		}
		seq = slices.Index(h.History(p.Origin), p.Pin.Outpoint)
		if seq < 0 {
			return content.VersionLocation{}, ErrPinnedUnavailable
		}
	}
	if p.Pin.Kind != "pin-seq" && p.Pin.Kind != "pin-outpoint" {
		return content.VersionLocation{}, ErrPinnedUnavailable
	}
	resolved, err := r.ResolveVersionAt(p.Origin, seq)
	if err != nil || resolved.Pending || (p.Pin.Kind == "pin-outpoint" && resolved.Outpoint != p.Pin.Outpoint) {
		return content.VersionLocation{}, ErrPinnedUnavailable
	}
	return resolved, nil
}

type pinnedViewState struct {
	pins map[string]sitesfile.Pin
}

// PinnedVersionView is the node content server's live pin-aware resolver. It
// applies pins only to current-version reads; explicit history remains raw.
type PinnedVersionView struct {
	Versions Versions
	state    atomic.Pointer[pinnedViewState]
}

func NewPinnedVersionView(versions Versions) *PinnedVersionView {
	v := &PinnedVersionView{Versions: versions}
	v.state.Store(&pinnedViewState{pins: make(map[string]sitesfile.Pin)})
	return v
}

func (v *PinnedVersionView) SetPins(pins map[string]sitesfile.Pin) {
	next := make(map[string]sitesfile.Pin, len(pins))
	for origin, pin := range pins {
		if pin.Kind != "" {
			next[origin] = pin
		}
	}
	v.state.Store(&pinnedViewState{pins: next})
}

func (v *PinnedVersionView) pinFor(origin string) sitesfile.Pin {
	state := v.state.Load()
	if state == nil {
		return sitesfile.Pin{}
	}
	return state.pins[origin]
}

func (v *PinnedVersionView) pinForLocator(locator string) (string, sitesfile.Pin) {
	state := v.state.Load()
	if state == nil {
		return locator, sitesfile.Pin{}
	}
	if pin := state.pins[locator]; pin.Kind != "" {
		return locator, pin
	}
	h, ok := v.Versions.(versionHistory)
	if !ok {
		return locator, sitesfile.Pin{}
	}
	for origin, pin := range state.pins {
		if slices.Contains(h.History(origin), locator) {
			return origin, pin
		}
	}
	return locator, sitesfile.Pin{}
}

func (v *PinnedVersionView) Latest(origin string) (string, error) {
	return NewPinnedVersions(v.Versions, origin, v.pinFor(origin)).Latest(origin)
}

func (v *PinnedVersionView) At(origin string, seq int) (string, error) {
	return NewPinnedVersions(v.Versions, origin, v.pinFor(origin)).At(origin, seq)
}

func (v *PinnedVersionView) ResolveVersion(origin string, seq int) (string, string, bool, error) {
	return NewPinnedVersions(v.Versions, origin, v.pinFor(origin)).ResolveVersion(origin, seq)
}

func (v *PinnedVersionView) ResolveVersionAt(locator string, seq int) (content.VersionLocation, error) {
	if seq != -1 {
		r, ok := v.Versions.(content.VersionResolver)
		if !ok {
			return content.VersionLocation{}, content.ErrNotTracked
		}
		return r.ResolveVersionAt(locator, seq)
	}
	origin, pin := v.pinForLocator(locator)
	return NewPinnedVersions(v.Versions, origin, pin).ResolveVersionAt(locator, seq)
}

func (v *PinnedVersionView) History(origin string) []string {
	if h, ok := v.Versions.(versionHistory); ok {
		return h.History(origin)
	}
	return nil
}
