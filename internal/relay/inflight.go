package relay

import "sync"

// flights counts relays in flight, per owner and node-wide.
type flights struct {
	mu       sync.Mutex
	max      int
	total    int
	perOwner map[string]int
}

func newFlights(max int) *flights {
	return &flights{max: max, perOwner: make(map[string]int)}
}

func (f *flights) acquire(owner string) (func(), bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.total >= f.max || f.perOwner[owner] >= MaxInFlightPerOwner {
		return nil, false
	}
	f.total++
	f.perOwner[owner]++
	var once sync.Once
	return func() {
		once.Do(func() {
			f.mu.Lock()
			defer f.mu.Unlock()
			f.total--
			if f.perOwner[owner]--; f.perOwner[owner] <= 0 {
				delete(f.perOwner, owner)
			}
		})
	}, true
}
