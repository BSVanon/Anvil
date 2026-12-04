package main

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"

	"github.com/BSVanon/Anvil/internal/counters"
	"github.com/BSVanon/Anvil/internal/goodneighbour"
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

func TestInfoTextShowsGoodNeighbourBlock(t *testing.T) {
	runtime := &infoRuntime{GoodNeighbour: goodneighbour.Snapshot{
		LimitTripped: true, RefusalAlert: true, DuplicateAdverts: 2,
		Hosts:             []goodneighbour.Host{{Host: "peer.example"}},
		RepeatedTemplates: []goodneighbour.RepeatedLine{{Template: "retry", Count: 3}},
	}}
	var output bytes.Buffer
	writeInfoWithRuntime(&output, "identity", "address", "token", false, false, nil, runtime)
	for _, want := range []string{
		"Good neighbour:", "limits: tripped", "refusal alarm: alert",
		"duplicate adverts: 2", "tracked hosts: 1", "repeated templates: 1",
	} {
		if !strings.Contains(output.String(), want) {
			t.Fatalf("anvil info text lacks %q:\n%s", want, output.String())
		}
	}
}
