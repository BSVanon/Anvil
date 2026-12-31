package testlog

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestLogLeakG2cNumberBeforeSentinel(t *testing.T) {
	s := For(t.Name())
	body := fmt.Sprintf(`{"counter":1e309,"debug":%q}`, s.Query)
	require.NoError(t, ValidateJSON([]byte(body)))
	require.Equal(t, []Finding{{Surface: "body", Kind: "query"}}, s.Find("body", body))
}
