package main

import (
	"bytes"
	"strings"
	"testing"
)

func TestGuidedWelcomeFundingByMode(t *testing.T) {
	for _, test := range []struct {
		name string
		env  map[string]string
		want string
	}{
		{name: "gateway known", env: map[string]string{"ANVIL_UNATTENDED": "1", "ANVIL_MODE": "gateway"}},
		{
			name: "standard known",
			env:  map[string]string{"ANVIL_UNATTENDED": "1", "ANVIL_MODE": "standard"},
			want: "\n  You will need about 1,000,000 satoshis (~$0.50 USD)\n  to fund the node's wallet. Have a BSV wallet ready.\n",
		},
		{
			name: "mode unknown",
			want: "\n  A standard node needs about 1,000,000 satoshis (~$0.50 USD) in its wallet; a gateway needs none.\n",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			var output bytes.Buffer
			showWelcome(guidedDeps{out: &output, env: mapEnv(test.env)})
			_, funding, ok := strings.Cut(output.String(), "    ▸ Show your wallet address to fund\n")
			if !ok || funding != test.want {
				t.Errorf("welcome funding text = %q, want %q", funding, test.want)
			}
		})
	}
}
