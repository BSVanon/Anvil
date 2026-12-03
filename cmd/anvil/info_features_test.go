package main

import (
	"bytes"
	"encoding/json"
	"os"
	"testing"

	"github.com/BSVanon/Anvil/internal/operatorview"
)

func goldenInfoRuntime() *infoRuntime {
	return &infoRuntime{
		Topology:      operatorview.Topology{},
		WithheldSends: &infoWithheldSends{},
		Features: []infoFeature{
			{Name: "automatic_upgrades", On: true},
			{Name: "broadcast", On: true, Key: "arc.enabled", Source: "default", Public: true},
			{Name: "closed_mesh", On: true, Key: "mesh.allowed_peers", Source: "config_file"},
			{Name: "content", On: true, Key: "content.serve", Source: "runtime_override", Public: true},
			{Name: "unlisted", On: false, Key: "mesh.unlisted", Source: "default"},
		},
	}
}

// The text output of `anvil info` with a features section is fixed.
func TestInfoFeaturesGolden(t *testing.T) {
	var out bytes.Buffer
	writeInfoWithRuntime(&out, "identity", "address", "token", false, false, goldenInfoRuntime().WithheldSends, goldenInfoRuntime())
	want, err := os.ReadFile("testdata/info_features.golden")
	if err != nil {
		t.Fatal(err)
	}
	if out.String() != string(want) {
		t.Fatalf("anvil info output changed.\ngot:\n%s\nwant:\n%s", out.String(), want)
	}
}

func TestInfoFeaturesJSONCarriesTheSameRows(t *testing.T) {
	var out bytes.Buffer
	runtime := goldenInfoRuntime()
	writeInfoWithRuntime(&out, "identity", "address", "token", true, false, runtime.WithheldSends, runtime)
	var got struct {
		Features []infoFeature `json:"features"`
	}
	if err := json.Unmarshal(out.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if len(got.Features) != len(runtime.Features) || got.Features[2].Source != "config_file" {
		t.Fatalf("features = %#v", got.Features)
	}
}

func TestInfoWithoutFeaturesPrintsNoSection(t *testing.T) {
	var out bytes.Buffer
	runtime := &infoRuntime{WithheldSends: &infoWithheldSends{}}
	writeInfoWithRuntime(&out, "identity", "address", "token", false, false, runtime.WithheldSends, runtime)
	if bytes.Contains(out.Bytes(), []byte("Features:")) {
		t.Fatalf("unexpected features section: %s", out.String())
	}
}
