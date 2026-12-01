package settings

import (
	"reflect"
	"testing"
)

func TestRenderValueOmitsEmptyMeshClassExposure(t *testing.T) {
	type meshClass struct {
		Name     string `toml:"name"`
		Exposure string `toml:"exposure,omitempty"`
	}
	class := meshClass{
		Name: "receive",
	}
	rendered, ok := renderValue(reflect.ValueOf(class), "mesh.classes").(map[string]any)
	if !ok {
		t.Fatalf("rendered class = %#v", rendered)
	}
	if _, exists := rendered["exposure"]; exists {
		t.Fatalf("rendered class includes empty exposure: %#v", rendered)
	}
}
