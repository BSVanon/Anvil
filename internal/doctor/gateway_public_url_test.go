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
	report := Collect(context.Background(), Inputs{
		Configured: true, GatewayEnabled: true, NamedPeerCount: 1, PublicURLPresent: true,
		PublicURLPublishers: publishers,
	})
	result := resultByID(t, report.Results, "gateway.public_url")
	named, _ := result.Fields["published_by"].([]string)
	if result.Status != StatusWarn || result.Code != "" || !slices.Equal(named, publishers) || result.Fields["present"] != true {
		t.Fatalf("gateway.public_url = %#v, want warn naming %v", result, publishers)
	}
	if result.Summary != "gateway public URL is published beyond this node's own answers" {
		t.Fatalf("summary = %q", result.Summary)
	}
	absent := resultByID(t, Collect(context.Background(), Inputs{Configured: true, GatewayEnabled: true}).Results, "gateway.public_url")
	if absent.Status != StatusOK || absent.Fields["present"] != false || absent.Summary != "gateway public URL is absent" {
		t.Fatalf("no URL = %#v", absent)
	}
}
