package content

import "errors"

// recordedOriginResolver can resolve a tracked locator from local recorded
// state, without the reconciliation that a normal version lookup performs.
type recordedOriginResolver interface {
	RecordedOrigin(locator string) (string, error)
}

// RecordedOriginResult describes whether a recorded-origin lookup could make
// a safe origin decision. Unknown is reserved for operational failures.
type RecordedOriginResult uint8

const (
	RecordedOriginInvalid RecordedOriginResult = iota
	RecordedOriginKnown
	RecordedOriginUnknown
)

// ResolveRecordedOrigin returns locator's recorded tracked origin. Resolvers
// without a local-only lookup use the version resolver directly so an
// operational error remains distinguishable from an untracked locator.
func (s *Server) ResolveRecordedOrigin(rawLocator string) (string, RecordedOriginResult) {
	locator, ok := versionOrigin(rawLocator)
	if !ok {
		return "", RecordedOriginInvalid
	}
	h := s.versions.Load()
	if h == nil {
		return locator, RecordedOriginKnown
	}
	r, ok := h.r.(recordedOriginResolver)
	if ok {
		origin, err := r.RecordedOrigin(locator)
		if originLookupNotTracked(err) {
			return locator, RecordedOriginKnown
		}
		if err != nil {
			return "", RecordedOriginUnknown
		}
		if origin, ok = versionOrigin(origin); ok {
			return origin, RecordedOriginKnown
		}
		return "", RecordedOriginUnknown
	}
	resolved, err := h.r.ResolveVersionAt(locator, 0)
	if originLookupNotTracked(err) {
		return locator, RecordedOriginKnown
	}
	if err != nil {
		return "", RecordedOriginUnknown
	}
	origin, ok := versionOrigin(resolved.Origin)
	if !ok {
		return "", RecordedOriginUnknown
	}
	return origin, RecordedOriginKnown
}

func originLookupNotTracked(err error) bool {
	return errors.Is(err, ErrNotTracked) || errors.Is(err, ErrNoVersion)
}
