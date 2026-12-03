package main

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"

	"github.com/BSVanon/Anvil/internal/counters"
)

func TestInfoShowsOperatorTrafficAndEarnings(t *testing.T) {
	reg := counters.NewRegistry()
	reg.Counter(counters.PaidRequests).Add(3)
	reg.Earn("brc121", 90)
	view := reg.Operator()
	rt := &infoRuntime{Traffic: &view}

	var text bytes.Buffer
	rt.writeTrafficText(&text)
	for _, want := range []string{"Traffic", counters.PaidRequests + ": 3", "Earnings in sats", "brc121: 90"} {
		if !strings.Contains(text.String(), want) {
			t.Fatalf("anvil info text lacks %q:\n%s", want, text.String())
		}
	}

	out := map[string]any{}
	rt.addTrafficJSON(out)
	encoded, err := json.Marshal(out)
	if err != nil || !strings.Contains(string(encoded), `"earnings_sats":{"brc121":{"total":90`) {
		t.Fatalf("anvil info -json traffic = %s (%v)", encoded, err)
	}

	var none bytes.Buffer
	(&infoRuntime{}).writeTrafficText(&none)
	if none.Len() != 0 {
		t.Fatalf("a node that did not answer printed traffic: %q", none.String())
	}
}
