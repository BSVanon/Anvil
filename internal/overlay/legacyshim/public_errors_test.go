package legacyshim

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/BSVanon/Anvil/internal/beefscan"
	"github.com/BSVanon/Anvil/internal/overlay/routeguard"
)

func TestLegacyGuardErrorsUseFixedWording(t *testing.T) {
	cases := []struct {
		name, want, code string
		err              error
	}{
		{"too complex", "BEEF too complex", beefscan.Code, fmt.Errorf("private cap detail: %w", routeguard.ErrTooComplex)},
		{"read timeout", "request body not received in time", "", fmt.Errorf("private pacing detail: %w", routeguard.ErrReadTimeout)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			w := httptest.NewRecorder()
			r := httptest.NewRequest(http.MethodPost, "/overlay/submit", nil)
			writeLegacyGuardError(w, r, tc.err)
			var body map[string]string
			if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
				t.Fatalf("decode body: %v", err)
			}
			if body["error"] != tc.want || body["code"] != tc.code {
				t.Fatalf("body = %#v, want error %q and code %q", body, tc.want, tc.code)
			}
		})
	}
}
