package testlog

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestLogLeakRouteClassGuards(t *testing.T) {
	for _, test := range []struct {
		pattern   string
		class     RouteClass
		store     string
		counted   bool
		wantError string
	}{
		{pattern: "GET /missing", wantError: "missing or invalid route class"},
		{pattern: "GET /{name}", class: NoInput, wantError: "binds a wildcard"},
		{pattern: "GET /prefix/", class: NoInput, wantError: "binds a wildcard"},
		{pattern: "GET /{$}", class: NoInput},
		{pattern: "GET /local/{name}", class: Local, wantError: "must name its store"},
		{pattern: "GET /local/{name}", class: Local, store: "local database"},
		{pattern: "GET /upstream/{name}", class: Upstream, wantError: "lacks a counted success probe"},
		{pattern: "GET /upstream/{name}", class: Upstream, counted: true},
	} {
		t.Run(test.pattern+"/"+string(test.class)+"/"+test.wantError, func(t *testing.T) {
			err := CheckRouteClass(test.pattern, test.class, test.store, test.counted)
			if test.wantError != "" {
				require.ErrorContains(t, err, test.wantError)
			} else {
				require.NoError(t, err)
			}
		})
	}
}
