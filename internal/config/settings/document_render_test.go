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

func TestRenderValueMasksMonitorURLsAfterHost(t *testing.T) {
	for _, test := range []struct {
		value string
		want  string
	}{
		{value: "https://token@example.test/private/path?secret=yes", want: "https://example.test/…"},
		{value: "http://[2001:db8::1]:8080/callback", want: "http://[2001:db8::1]:8080/…"},
		{value: "://not a URL", want: "<set>"},
	} {
		got := renderValue(reflect.ValueOf(test.value), "monitor.ping_url")
		if got != test.want {
			t.Errorf("renderValue(%q) = %q, want %q", test.value, got, test.want)
		}
	}
}
