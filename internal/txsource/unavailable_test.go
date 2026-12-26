package txsource

import (
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"testing"
)

func TestUnavailableIsProviderWideOnly(t *testing.T) {
	for _, c := range []struct {
		err  error
		want bool
	}{
		{&statusError{code: http.StatusBadRequest}, false},
		{&statusError{code: http.StatusForbidden}, false},
		{&statusError{code: http.StatusUnprocessableEntity}, false},
		{&statusError{code: http.StatusInternalServerError}, true},
		{&statusError{code: 599}, true},
		{&statusError{code: 600}, false},
		{fmt.Errorf("bananablocks: %w", &statusError{code: http.StatusServiceUnavailable}), true},
		{&url.Error{Op: "Get", URL: "https://provider.invalid", Err: errors.New("connection refused")}, true},
		{errProviderNotFound, false},
		{ErrMiss, false},
		{errCannotConfirm, false},
		{errUnusableStatus, false},
	} {
		if got := Unavailable(c.err); got != c.want {
			t.Errorf("Unavailable(%v) = %t, want %t", c.err, got, c.want)
		}
	}
}
