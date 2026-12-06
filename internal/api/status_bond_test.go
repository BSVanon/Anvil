package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestStatusPublishesConfiguredBondMinimumOnlyWhenPositive(t *testing.T) {
	for _, test := range []struct {
		name    string
		minimum int
		want    bool
	}{
		{name: "zero omitted"},
		{name: "positive published", minimum: 25000, want: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			srv := testServerWithConfig(t, func(cfg *ServerConfig) { cfg.Earnings.BondMinSats = test.minimum })
			answer := httptest.NewRecorder()
			srv.Handler().ServeHTTP(answer, httptest.NewRequest(http.MethodGet, "/status", nil))
			var body map[string]json.RawMessage
			if err := json.Unmarshal(answer.Body.Bytes(), &body); err != nil {
				t.Fatal(err)
			}
			bond, present := body["bond"]
			if present != test.want {
				t.Fatalf("bond present=%v, want %v: %s", present, test.want, answer.Body.String())
			}
			if test.want {
				var published struct {
					MinSats int `json:"min_sats"`
				}
				if err := json.Unmarshal(bond, &published); err != nil || published.MinSats != test.minimum {
					t.Fatalf("published bond=%s error=%v", bond, err)
				}
			}
		})
	}
}
