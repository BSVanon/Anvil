package doctor

import (
	"context"
	"slices"
	"testing"
)

// A closed gateway whose URL nothing publishes passes; one whose URL a path
// publishes warns and names it.
func TestGatewayPublicURLPassesWhenNothingPublishes(t *testing.T) {
	report := Collect(context.Background(), Inputs{
		Configured: true, GatewayEnabled: true, NamedPeerCount: 1, PublicURLPresent: true,
	})
	result := resultByID(t, report.Results, "gateway.public_url")
	if result.Status != StatusOK || result.Fields["present"] != true || result.Fields["published_by"] != nil {
		t.Fatalf("gateway.public_url = %#v, want ok with present and no published_by", result)
	}
	if result.Summary != "gateway public URL is used only in this node's own answers" {
		t.Fatalf("summary = %q", result.Summary)
	}
}

func TestGatewayPublicURLRow(t *testing.T) {
	publishers := []string{"ship_slap_adverts", "uhrp_file_adverts", "push_subject"}
	row := func(unchosen []string) Result {
		return resultByID(t, Collect(context.Background(), Inputs{
			Configured: true, GatewayEnabled: true, NamedPeerCount: 1, PublicURLPresent: true,
			PublicURLPublishers: publishers, PublicURLUnchosen: unchosen,
		}).Results, "gateway.public_url")
	}
	warned := row([]string{"push_subject"})
	named, _ := warned.Fields["published_by"].([]string)
	notChosen, _ := warned.Fields["not_chosen"].([]string)
	if warned.Status != StatusWarn || warned.Code != "" || !slices.Equal(named, publishers) || !slices.Equal(notChosen, []string{"push_subject"}) {
		t.Fatalf("gateway.public_url = %#v, want warn naming push_subject", warned)
	}
	if warned.Summary != "gateway public URL is published by paths this closed gateway did not choose" {
		t.Fatalf("warn summary = %q", warned.Summary)
	}
	chosen := row(nil)
	named, _ = chosen.Fields["published_by"].([]string)
	if chosen.Status != StatusOK || !slices.Equal(named, publishers) || chosen.Fields["not_chosen"] != nil ||
		chosen.Summary != "gateway public URL is published as this node's configuration chooses" {
		t.Fatalf("chosen publishers = %#v, want ok naming them", chosen)
	}
	absent := resultByID(t, Collect(context.Background(), Inputs{Configured: true, GatewayEnabled: true}).Results, "gateway.public_url")
	if absent.Status != StatusOK || absent.Fields["present"] != false || absent.Summary != "gateway public URL is absent" {
		t.Fatalf("no URL = %#v", absent)
	}
}
