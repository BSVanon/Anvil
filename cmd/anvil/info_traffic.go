package main

import (
	"fmt"
	"io"
	"sort"
)

// addTrafficJSON adds the operator's traffic view (every family, hourly
// buckets, earnings per payment method) to `anvil info -json`.
func (r *infoRuntime) addTrafficJSON(out map[string]any) {
	if r != nil && r.Traffic != nil {
		out["traffic"] = r.Traffic
	}
	if r != nil {
		out["good_neighbour"] = r.GoodNeighbour
	}
}

func (r *infoRuntime) writeGoodNeighbourText(w io.Writer) {
	if r == nil {
		return
	}
	state := r.GoodNeighbour
	limit := "clear"
	if state.LimitTripped {
		limit = "tripped"
	}
	refusals := "clear"
	if state.RefusalAlert {
		refusals = "alert"
	}
	_, _ = fmt.Fprintln(w, "Good neighbour:")
	_, _ = fmt.Fprintf(w, "  limits: %s; refusal alarm: %s\n", limit, refusals)
	_, _ = fmt.Fprintf(w, "  duplicate adverts: %d; tracked hosts: %d; repeated templates: %d\n",
		state.DuplicateAdverts, len(state.Hosts), len(state.RepeatedTemplates))
}

// writeTrafficText prints the operator's traffic view in the text output of
// `anvil info`.
func (r *infoRuntime) writeTrafficText(w io.Writer) {
	if r == nil || r.Traffic == nil {
		return
	}
	t := r.Traffic
	_, _ = fmt.Fprintln(w, "Traffic (total, last 24 completed hours, this hour):")
	names := make([]string, 0, len(t.Families))
	for name := range t.Families {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		f := t.Families[name]
		visibility := ""
		if !f.Public {
			visibility = " (operator only)"
		}
		_, _ = fmt.Fprintf(w, "  %s: %d, %d, %d%s\n", name, f.Total, f.Last24h, f.CurrentHour, visibility)
	}
	if len(t.Earnings) == 0 {
		return
	}
	_, _ = fmt.Fprintln(w, "Earnings in sats by payment method (operator only):")
	methods := make([]string, 0, len(t.Earnings))
	for method := range t.Earnings {
		methods = append(methods, method)
	}
	sort.Strings(methods)
	for _, method := range methods {
		e := t.Earnings[method]
		_, _ = fmt.Fprintf(w, "  %s: %d, %d, %d\n", method, e.Total, e.Last24h, e.CurrentHour)
	}
}
