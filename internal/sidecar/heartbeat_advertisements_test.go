package sidecar

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestHeartbeatAdvertisementExtractionBounds(t *testing.T) {
	const ad = `{"name":"sample","path":"/svc/sample/","auth":"none","price_sats":0,"methods":["GET"]}`
	got, present := AdvertisementsFromHeartbeat(`{"ignored":{"services":null},"\u0073ervices":[` + ad + `],"end":"}\",]"}`)
	require.True(t, present)
	require.Len(t, got, 1)
	require.Equal(t, "sample", got[0].Name)

	oversize := `{"services":["` + strings.Repeat("x", maxAdvertisementBytes+1) + `"]}`
	require.Zero(t, testing.AllocsPerRun(10, func() { _, _ = AdvertisementsFromHeartbeat(oversize) }))
	for _, payload := range []string{
		oversize,
		`{"services":[` + ad + `],"Services":[` + ad + `]}`,
		`{"services":[` + strings.Replace(ad, `"methods":["GET"]`, `"methods":[1,2,3,4,5,6],"methods":["GET"]`, 1) + `]}`,
	} {
		got, present := AdvertisementsFromHeartbeat(payload)
		require.True(t, present)
		require.Empty(t, got)
	}
}
