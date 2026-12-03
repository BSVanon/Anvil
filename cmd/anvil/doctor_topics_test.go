package main

import "testing"

func TestDoctorCountsEveryDeclaredReindexSuggestion(t *testing.T) {
	health := map[string]interface{}{
		"declared_reindex_suggested": []interface{}{"tm_alpha", "tm_beta", 3},
	}
	if issues := doctorDeclaredReindexSuggestions(health); issues != 2 {
		t.Fatalf("issues=%d", issues)
	}
}
