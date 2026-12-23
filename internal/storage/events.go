package storage

// Event kinds a Store reports to its hooks.
const (
	EventStored  = "stored"
	EventRenewed = "renewed"
	EventExpired = "expired"
)

// EventHooks receive one call per kept upload (ReportStored), admitted renewal
// and expired object. Each gets the content hash, size in bytes and expiry in Unix
// seconds, and nothing else: no content, no uploader identity. Renewed and
// Expired run under the store's lock, Stored in the caller's goroutine after
// the upload's advert outcome; none may block.
type EventHooks struct {
	Stored  func(hash string, size, expiry int64)
	Renewed func(hash string, size, expiry int64)
	Expired func(hash string, size, expiry int64)
}

// SetSidecarEvents installs the event hooks; nil hooks are skipped.
func (s *Store) SetSidecarEvents(hooks EventHooks) { s.events.Store(&hooks) }

func (s *Store) emit(kind string, obj Object) {
	hooks := s.events.Load()
	if hooks == nil {
		return
	}
	hook := hooks.Stored
	switch kind {
	case EventRenewed:
		hook = hooks.Renewed
	case EventExpired:
		hook = hooks.Expired
	}
	if hook != nil {
		hook(obj.Hash, obj.Size, obj.Expiry)
	}
}

// ReportStored reports an uploaded object the node keeps. Put commits it, but
// the upload handlers delete it again when its advert cannot be minted, so they
// call this only after AdvertiseObject says to keep it: an object that was
// deleted never reaches the feed.
func (s *Store) ReportStored(obj Object) { s.emit(EventStored, obj) }
