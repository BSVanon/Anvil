package doctor

import (
	"context"
	"testing"
)

const silenceTestKey = "02aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"

func peerSilenceRows(result *Result) []Result {
	inputs := Inputs{}
	if result != nil {
		inputs.LocalResults = []Result{*result}
	}
	var rows []Result
	for _, row := range Collect(context.Background(), inputs).Results {
		if row.ID == PeerSilenceID {
			rows = append(rows, row)
		}
	}
	return rows
}

func TestPeerSilenceRowIsOptional(t *testing.T) {
	if rows := peerSilenceRows(nil); len(rows) != 0 {
		t.Fatalf("row present with no observation: %+v", rows)
	}
}

func TestPeerSilenceRowCarriesCountsAndKeysOnly(t *testing.T) {
	rows := peerSilenceRows(&Result{ID: PeerSilenceID, Status: StatusWarn, Fields: map[string]any{
		"watched": 2, "silent": 1, "silent_peers": []string{silenceTestKey},
	}})
	if len(rows) != 1 || rows[0].Status != StatusWarn || rows[0].Section != "mesh" || rows[0].Summary != "check needs attention" {
		t.Fatalf("rows = %+v", rows)
	}
	if peers, _ := rows[0].Fields["silent_peers"].([]string); len(peers) != 1 || peers[0] != silenceTestKey {
		t.Fatalf("fields = %+v", rows[0].Fields)
	}
	rows = peerSilenceRows(&Result{ID: PeerSilenceID, Status: StatusOK, Summary: "free text", Fields: map[string]any{
		"watched": 1, "silent": 0, "endpoint": "wss://peer.example",
	}})
	if len(rows) != 1 || rows[0].Code != CodeInvalidResult || len(rows[0].Fields) != 0 || rows[0].Summary != "check needs attention" {
		t.Fatalf("a field outside the contract must void the row: %+v", rows)
	}
}

func TestPeerSilenceRowOkHasTheFixedSummary(t *testing.T) {
	rows := peerSilenceRows(&Result{ID: PeerSilenceID, Status: StatusOK, Summary: "anything", Fields: map[string]any{"watched": 1, "silent": 0}})
	if len(rows) != 1 || rows[0].Status != StatusOK || rows[0].Summary != "check passed" {
		t.Fatalf("rows = %+v", rows)
	}
}
