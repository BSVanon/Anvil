package capbox

import "sync"

// feedHub wakes the readers waiting on a feed when it gets a post or is
// deleted. A waiter takes the channel before reading, so a post that lands
// between its read and its wait still wakes it. An entry lives only while a
// waiter holds it: the last release removes it, so a deleted feed or an ended
// stream leaves nothing behind.
type feedHub struct {
	mu      sync.Mutex
	entries map[string]*hubEntry
}

type hubEntry struct {
	ch   chan struct{}
	refs int
}

func newFeedHub() *feedHub { return &feedHub{entries: make(map[string]*hubEntry)} }

func (h *feedHub) watch(id string) (<-chan struct{}, func()) {
	h.mu.Lock()
	defer h.mu.Unlock()
	e, ok := h.entries[id]
	if !ok {
		e = &hubEntry{ch: make(chan struct{})}
		h.entries[id] = e
	}
	e.refs++
	var once sync.Once
	return e.ch, func() {
		once.Do(func() {
			h.mu.Lock()
			defer h.mu.Unlock()
			if e.refs--; e.refs <= 0 && h.entries[id] == e {
				delete(h.entries, id)
			}
		})
	}
}

func (h *feedHub) notify(id string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if e, ok := h.entries[id]; ok {
		close(e.ch)
		delete(h.entries, id)
	}
}

func (h *feedHub) size() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.entries)
}

// FeedWatch returns a channel that closes when the feed next changes (a post
// or its deletion) and a release to call when the caller stops waiting. Take
// it before reading posts, then wait on it.
func (s *Store) FeedWatch(id string) (<-chan struct{}, func()) {
	fs := s.feeds.Load()
	if fs == nil {
		ch := make(chan struct{})
		close(ch)
		return ch, func() {}
	}
	return fs.hub.watch(id)
}

// FeedWatchEntries is the number of feeds with a waiter now (for tests and
// diagnostics; it names no feed).
func (s *Store) FeedWatchEntries() int {
	if fs := s.feeds.Load(); fs != nil {
		return fs.hub.size()
	}
	return 0
}
