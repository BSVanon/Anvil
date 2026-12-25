package api

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// degradedOfferGoldenFile holds the header quotes each step-2 route answered
// on 4851987d, before it took forms, while the payment recovery store could
// take a header payment's record but not one of the largest multipart
// payment's: little free disk, a read-only directory, or a file in its place.
// Regenerate on that tree only, with this file copied in:
//
//	ANVIL_UPDATE_DEGRADED_GOLDEN=1 go test ./internal/api -run '^TestStep2DegradedOffersMatchBase$'
const degradedOfferGoldenFile = "testdata/degraded_offer_golden_4851987d.json"

// While a large payment's record cannot be made but a header payment's can
// (low disk), each step-2 route answers a header quote exactly as 4851987d
// did: the offer it made before it took forms, with no multipart transport
// (BRC-118 §4.1; SDK 4.1.1 then aborts a payment over 8 KiB before sending
// it), compared against a BASE run. The golden also holds 4851987d's quotes
// for a read-only directory and a file in its place; since fix 2 those
// states record no payment and quote nothing, as a full store
// (TestStep2UnwritableRecoveryNeverQuotes): the bug fix this test pins is
// that 4851987d quoted there.
func TestStep2DegradedOffersMatchBase(t *testing.T) {
	got := map[string]goldenExchange{}
	for _, state := range []string{"low-disk", "read-only", "file"} {
		if os.Getenv("ANVIL_UPDATE_DEGRADED_GOLDEN") == "" && state != "low-disk" {
			continue
		}
		for row, n := range newStep2Nodes(t) {
			recovery := n.srv.paymentGate.brc105.recovery
			switch state {
			case "low-disk":
				// Room for a header payment's record, not for 12 MiB.
				setRecoveryDiskFree(recovery, func(string) (int64, error) { return 1 << 20, nil })
			case "read-only":
				require.NoError(t, os.Chmod(recovery.dir, 0o500))
				t.Cleanup(func() { _ = os.Chmod(recovery.dir, 0o700) })
			case "file":
				require.NoError(t, os.RemoveAll(recovery.dir))
				require.NoError(t, os.WriteFile(recovery.dir, []byte("not a directory"), 0o600))
				t.Cleanup(func() { _ = os.Remove(recovery.dir); _ = os.MkdirAll(filepath.Clean(recovery.dir), 0o700) })
			}
			client := n.sdkClient(t, payingClient(t, brc105BuiltValid))
			reply := client.send(n.prepare(sdk411VectorOf(t, step2PlainVectors[row], "header").Steps[0], n.quote()))
			got[state+" "+row] = goldenExchangeOfReply(reply)
		}
	}
	if os.Getenv("ANVIL_UPDATE_DEGRADED_GOLDEN") != "" {
		raw, err := json.MarshalIndent(got, "", " ")
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(degradedOfferGoldenFile, append(raw, '\n'), 0o644))
		return
	}
	raw, err := os.ReadFile(degradedOfferGoldenFile)
	require.NoError(t, err)
	var want map[string]goldenExchange
	require.NoError(t, json.Unmarshal(raw, &want))
	names := make([]string, 0, len(want))
	for name, exchange := range want {
		if !strings.HasPrefix(name, "low-disk ") {
			require.Equal(t, http.StatusPaymentRequired, exchange.Status, "4851987d quoted in %s", name)
			continue
		}
		names = append(names, name)
	}
	sort.Strings(names)
	require.Len(t, names, 4)
	require.Len(t, got, len(names))
	for _, name := range names {
		require.Equal(t, want[name], got[name], name)
		require.Empty(t, got[name].Headers["X-Bsv-Payment-Transports"], name)
	}
}

// goldenExchangeOfReply is a reply as goldenCapture records an exchange.
func goldenExchangeOfReply(reply sdk411Reply) goldenExchange {
	exchange := goldenExchange{Status: reply.status, Headers: map[string]string{}, Body: goldenNormalize(reply.body)}
	for name, values := range reply.header {
		if goldenDroppedHeader(name) {
			continue
		}
		value := strings.Join(values, "|")
		if goldenVolatileHeaders[name] {
			value = "<" + name + ">"
		}
		exchange.Headers[name] = value
	}
	return exchange
}
