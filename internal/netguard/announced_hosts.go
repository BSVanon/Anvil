package netguard

import "sync"

// announced holds the origins that operator-named peers announced, by the
// source that listed them: they are trusted exactly as the operator's own.
var announced struct {
	sync.RWMutex
	bySource map[string]map[string]struct{}
}

// SetAnnouncedHosts replaces the origins one source announced. The node calls
// it with the overlay URLs that peers the operator named (an identity key in
// mesh.allowed_peers or a class, or an identity proven on a connection this
// node dialed to a configured seed) announced in an advert in its own
// admission-verified SHIP store; each is trusted at its exact scheme, host and
// port only. A set replaces the source's earlier one whole. A source that
// announces nothing, or a peer the operator no longer names, drops out the
// next time the source is set. URLs from any other peer are not passed here,
// so they stay on the Public transport.
func SetAnnouncedHosts(source string, urls []string) {
	keys := make(map[string]struct{}, len(urls))
	for _, u := range urls {
		for _, key := range entryKeys(u) {
			keys[key] = struct{}{}
		}
	}
	announced.Lock()
	defer announced.Unlock()
	if len(keys) == 0 {
		delete(announced.bySource, source)
		return
	}
	if announced.bySource == nil {
		announced.bySource = make(map[string]map[string]struct{})
	}
	announced.bySource[source] = keys
}

// RetainAnnouncedSources drops every source for which keep is false, at once.
func RetainAnnouncedSources(keep func(source string) bool) {
	announced.Lock()
	defer announced.Unlock()
	for source := range announced.bySource {
		if !keep(source) {
			delete(announced.bySource, source)
		}
	}
}

func announcedTrusted(key string) bool {
	announced.RLock()
	defer announced.RUnlock()
	for _, keys := range announced.bySource {
		if _, ok := keys[key]; ok {
			return true
		}
	}
	return false
}
