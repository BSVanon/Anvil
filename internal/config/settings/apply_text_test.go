package settings_test

import (
	"strings"
	"testing"

	"github.com/BSVanon/Anvil/internal/config"
	"github.com/BSVanon/Anvil/internal/config/settings"
)

func TestApplyTextGoldens(t *testing.T) {
	tests := []struct {
		name       string
		input      string
		assignment string
		want       string
	}{
		{
			name:       "replace",
			input:      "[node]\nname = \"old\"\n",
			assignment: "node.name=new",
			want:       "[node]\nname = \"new\"\n",
		},
		{
			name:       "insert after table header",
			input:      "[node]\n# keep this note\nname = \"old\"\n",
			assignment: "node.contact=contact@example.invalid",
			want:       "[node]\ncontact = \"contact@example.invalid\"\n# keep this note\nname = \"old\"\n",
		},
		{
			name:       "new table",
			input:      "# opening comment\n[node]\nname = \"old\"\n",
			assignment: "content.serve=off",
			want:       "# opening comment\n[node]\nname = \"old\"\n\n[content]\nserve = \"off\"\n",
		},
		{
			name:       "comments kept",
			input:      "# opening comment\n[content] # table comment\nserve = \"all\" # value comment\n# closing comment\n",
			assignment: "content.serve=scoped",
			want:       "# opening comment\n[content] # table comment\nserve = \"scoped\" # value comment\n# closing comment\n",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			assignment, err := settings.ParseAssignment(config.Config{}, test.assignment)
			if err != nil {
				t.Fatal(err)
			}
			got, err := settings.ApplyText(test.input, assignment)
			if err != nil {
				t.Fatal(err)
			}
			if got != test.want {
				t.Fatalf("golden mismatch\n--- got ---\n%s--- want ---\n%s", got, test.want)
			}
		})
	}
}

func TestApplyTextRefusalGoldens(t *testing.T) {
	tests := []struct {
		name       string
		input      string
		assignment string
	}{
		{"multi-line value", "[peers]\nseeds = [\n  \"ws://one\",\n]\n", "peers.seeds=[]"},
		{"array of tables", "[[junglebus.subscriptions]]\nid = \"one\"\n", "junglebus.subscriptions=[]"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			assignment, err := settings.ParseAssignment(config.Config{}, test.assignment)
			if err != nil {
				t.Fatal(err)
			}
			_, err = settings.ApplyText(test.input, assignment)
			if err == nil || !strings.Contains(err.Error(), "edit by hand") {
				t.Fatalf("error = %v, want edit by hand refusal", err)
			}
		})
	}
}
