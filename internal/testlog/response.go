package testlog

import (
	"net/http"
	"strconv"
	"testing"

	"github.com/stretchr/testify/require"
)

func RequireRefusalHeaders(t *testing.T, want, actual http.Header, dynamic []string, wireBody string) {
	t.Helper()
	for _, name := range dynamic {
		values := actual.Values(name)
		require.Len(t, values, 1, name)
		require.NotEmpty(t, values[0], name)
		switch name {
		case "Date":
			_, err := http.ParseTime(values[0])
			require.NoError(t, err)
		case "Content-Length":
			require.Equal(t, strconv.Itoa(len(wireBody)), values[0])
		}
		want[name] = values
	}
	require.Equal(t, want, actual, "exact refusal header set")
}
