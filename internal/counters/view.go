package counters

// PublicView is the traffic block of public /stats: family totals only.
// Totals run to the end of the last completed hour, and Last24h sums the
// last 24 completed hours, so the current hour never shows.
type PublicView struct {
	Totals  map[string]uint64 `json:"totals"`
	Last24h map[string]uint64 `json:"last_24h"`
	AsOf    string            `json:"as_of"` // start of the current hour, RFC 3339
}

// Public returns the public view. Operator-only families (earnings, and
// any family registered with Public false) are left out.
func (r *Registry) Public() PublicView {
	cur := r.current()
	r.mu.RLock()
	defer r.mu.RUnlock()
	v := PublicView{Totals: map[string]uint64{}, Last24h: map[string]uint64{}, AsOf: hourStart(cur)}
	for _, c := range r.families {
		if !c.spec.Public || isEarning(c.spec.Name) {
			continue
		}
		v.Totals[c.spec.Name] = c.completedTotal(cur)
		v.Last24h[c.spec.Name] = c.sumHours(cur-PublicWindowHours, cur-1)
	}
	return v
}

// completedTotal is the lifetime total without the current hour and
// without stored hours the clock has not reached.
func (c *Counter) completedTotal(cur int64) uint64 {
	hour := c.at(cur) // the bucket before total: see Counter.Add
	fut := c.fut.Load()
	total := c.total.Load()
	if hour+fut > total {
		return 0
	}
	return total - hour - fut
}

// Hour is one hourly bucket of the operator view.
type Hour struct {
	Start  string            `json:"start"` // RFC 3339
	Values map[string]uint64 `json:"values"`
}

// Earning is the sats earned through one payment method.
type Earning struct {
	Total       uint64 `json:"total"`
	Last24h     uint64 `json:"last_24h"`
	CurrentHour uint64 `json:"current_hour"`
}

// FamilyView is one family in the operator view.
type FamilyView struct {
	Public      bool   `json:"public"`
	Total       uint64 `json:"total"`
	Last24h     uint64 `json:"last_24h"`
	CurrentHour uint64 `json:"current_hour"`
	Help        string `json:"help,omitempty"`
}

// OperatorView is everything: every family with the current hour, the
// hourly buckets, and earnings per payment method. It is for the
// authenticated operator only (/admin/node, anvil info) and is never
// built for a public route.
type OperatorView struct {
	Families map[string]FamilyView `json:"families"`
	Hourly   []Hour                `json:"hourly"` // oldest first, completed hours, then the current hour
	Earnings map[string]Earning    `json:"earnings_sats"`
	// Persisted is false when the counters are not being saved: the store
	// did not open, or the last flush failed.
	Persisted bool `json:"persisted"`
}

// Operator returns the full view.
func (r *Registry) Operator() OperatorView {
	cur := r.current()
	r.mu.RLock()
	defer r.mu.RUnlock()
	v := OperatorView{Families: map[string]FamilyView{}, Earnings: map[string]Earning{}, Persisted: r.persisted()}
	for _, c := range r.families {
		last := c.sumHours(cur-PublicWindowHours, cur-1)
		if method, ok := earningMethod(c.spec.Name); ok {
			v.Earnings[method] = Earning{Total: c.total.Load(), Last24h: last, CurrentHour: c.at(cur)}
			continue
		}
		v.Families[c.spec.Name] = FamilyView{Public: c.spec.Public, Total: c.total.Load(), Last24h: last,
			CurrentHour: c.at(cur), Help: c.spec.Help}
	}
	for h := cur - HistoryHours; h <= cur; h++ {
		values := map[string]uint64{}
		for _, c := range r.families {
			if isEarning(c.spec.Name) {
				continue
			}
			if x := c.at(h); x > 0 {
				values[c.spec.Name] = x
			}
		}
		if len(values) > 0 {
			v.Hourly = append(v.Hourly, Hour{Start: hourStart(h), Values: values})
		}
	}
	return v
}

// persisted reports whether the counters are being saved. reg.mu is held.
func (r *Registry) persisted() bool { return r.persist != nil && !r.flushFailed.Load() }

func earningMethod(name string) (string, bool) {
	if isEarning(name) {
		return name[len(earningsPrefix):], true
	}
	return "", false
}
