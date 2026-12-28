package main

import (
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/netguard"
	"github.com/BSVanon/Anvil/internal/testlog"
	"github.com/stretchr/testify/require"
)

func TestLogLeakGR2HostedReleaseManifest(t *testing.T) {
	for _, row := range []struct {
		name   string
		status int
	}{
		{"typed metadata", http.StatusOK},
		{"upstream refusal", http.StatusBadGateway},
		{"malformed metadata", http.StatusOK},
	} {
		t.Run(row.name, func(t *testing.T) {
			s := testlog.For("manifest/" + row.name)
			capture := testlog.Start(t)
			const endpoint = "https://releases.example.org/latest"
			calls := 0
			netguard.SetRoundTripperForTest(t, testlog.TransportFunc(func(r *http.Request) (*http.Response, error) {
				calls++
				require.Equal(t, http.MethodGet, r.Method)
				require.Equal(t, endpoint, r.URL.String())
				body := s.Upstream
				if row.name == "typed metadata" {
					body = fmt.Sprintf(`{"tag_name":"v3.11.0","published_at":"2026-12-01T00:00:00Z","draft":false,"prerelease":false,"description":%q}`, s.Upstream)
				}
				return &http.Response{StatusCode: row.status, Header: http.Header{
					"Date":              {time.Date(2026, 12, 2, 0, 0, 0, 0, time.UTC).Format(http.TimeFormat)},
					"X-Upstream-Detail": {s.Upstream},
				}, Body: io.NopCloser(strings.NewReader(body))}, nil
			}))
			result, err := resolveLatestAutoReleaseAt(endpoint, "https://releases.example.org/download", "binary", newUpgradeMetadataHTTPClient())
			require.Equal(t, 1, calls)
			found := s.InOutput(capture.Finish())
			switch row.name {
			case "typed metadata":
				require.NoError(t, err)
				require.Equal(t, "v3.11.0", result.Target.tag)
				require.Equal(t, "hosted", result.Source)
				found = append(found, s.Find("manifest result", fmt.Sprint(result))...)
			case "upstream refusal":
				require.Error(t, err)
				require.True(t, isHTTPStatus(err, row.status))
				found = append(found, s.Find("manifest error", err.Error())...)
			case "malformed metadata":
				require.ErrorContains(t, err, "parse GitHub response")
				found = append(found, s.Find("manifest error", err.Error())...)
			}
			testlog.Check(t, found)
		})
	}
}
