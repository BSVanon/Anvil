package handles

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestSelectMessageBoxHost(t *testing.T) {
	const first = "HTTPS://FIRST.EXAMPLE.ORG:443/Keep/Case/"
	const normal = "https://first.example.org/Keep/Case"
	const second = "https://second.example.org/path"
	boundary := "https://first.example.org/" + strings.Repeat("x", 486)
	require.Len(t, boundary, 512)
	for name, raw := range map[string]string{
		"plaintext":  "http://first.example.org",
		"localhost":  "https://localhost",
		"private IP": "https://10.0.0.1",
		"userinfo":   "https://name@first.example.org",
		"query":      first + "?a=b",
		"lone query": first + "?",
		"fragment":   first + "#anchor",
		"escaped":    first + "a%3Fb",
		"over 512":   boundary + "x",
		"normaliser": "wss://first.example.org",
	} {
		t.Run(name, func(t *testing.T) {
			host, ok := SelectMessageBoxHost([]string{raw})
			require.False(t, ok)
			require.Empty(t, host)
			host, ok = SelectMessageBoxHost([]string{raw, first, second})
			require.True(t, ok)
			require.Equal(t, normal, host)
		})
	}
	host, ok := SelectMessageBoxHost([]string{boundary, first})
	require.True(t, ok)
	require.Equal(t, boundary, host)
}
