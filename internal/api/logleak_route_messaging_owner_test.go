package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/envelope"
	"github.com/BSVanon/Anvil/internal/messaging"
	"github.com/BSVanon/Anvil/internal/push"
	"github.com/BSVanon/Anvil/internal/testlog"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/stretchr/testify/require"
)

func logLeakMessageHome(pattern string, methods ...string) logLeakCountedProbe {
	return func(t *testing.T, checks *logLeakProbeChecks) {
		for _, method := range methods {
			checks.run(t, method, func(t *testing.T) {
				logLeakMessageProbe(pattern, method, logLeakHomeFixture(method))(t, checks)
			})
		}
	}
}

func logLeakHomeFixture(method string) logLeakMessageFixture {
	return func(t *testing.T, srv *Server, s *testlog.Sentinels, member *ec.PrivateKey, owner, home string, success bool, clock *logLeakReadClock) logLeakMessageCase {
		claim := signedHTTPPrivateHome(t, member, []string{home}, time.Now().UnixMilli())
		s.Path, s.Upstream = home, claim.Signature
		storedClaim := claim
		storedClaim.EgressFloor = envelope.EgressMembersOnly
		homes := srv.messagingPolicy.PrivateHomes
		if success == (method == http.MethodGet) {
			require.NoError(t, homes.ApplyLocal(t.Context(), claim, nil, nil))
		}
		if method == http.MethodGet {
			other, decoyOwner, _ := newKeyWallet(t)
			decoy := signedHTTPPrivateHome(t, other, []string{home}, time.Now().UnixMilli())
			require.NoError(t, homes.ApplyLocal(t.Context(), decoy, nil, nil))
			clock.arm((*messaging.PrivateHomeStore).Current)
			var write logLeakFreshWrite
			echoes := map[string]string{"claim.member": owner, "claim.homes.*": home, "claim.signature": claim.Signature}
			if success {
				write = func(string) {
					issuedAt := max(time.Now().UnixMilli(), claim.IssuedAt+1)
					fresh := signedHTTPPrivateHome(t, member, []string{home}, issuedAt)
					require.NoError(t, homes.ApplyLocal(t.Context(), fresh, nil, nil))
					echoes["claim.signature"] = fresh.Signature
					echoes["claim.issuedAt"] = fmt.Sprint(fresh.IssuedAt)
					echoes["claim.expiresAt"] = fmt.Sprint(fresh.ExpiresAt)
					s.RegisterExact("fresh claim signature", echoes["claim.signature"])
					s.RegisterExact("fresh claim issuedAt", echoes["claim.issuedAt"])
					s.RegisterExact("fresh claim expiresAt", echoes["claim.expiresAt"])
					storedClaim = fresh
					storedClaim.EgressFloor = envelope.EgressMembersOnly
				}
			}
			return logLeakMessageCase{
				failure:    logLeakCodedError(404, "ERR_NO_CLAIM", "No current private home claim exists."),
				freshWrite: write,
				success: func(body string) (string, int) {
					raw, err := json.Marshal(storedClaim)
					require.NoError(t, err)
					require.NotContains(t, body, decoyOwner)
					return fmt.Sprintf(`{"status":"success","claim":%s}`, raw), clock.witness(t, 2)
				},
				echoes: echoes,
			}
		}
		s.RegisterExact("claim.issuedAt", fmt.Sprint(claim.IssuedAt))
		s.RegisterExact("claim.expiresAt", fmt.Sprint(claim.ExpiresAt))
		return logLeakMessageCase{
			payload: map[string]any{"claim": claim},
			failure: logLeakCodedError(409, "ERR_CLAIM_STALE", "A newer private home record is already stored."),
			success: func(string) (string, int) {
				got, stored, err := homes.Current(owner)
				require.NoError(t, err)
				require.True(t, stored)
				require.Equal(t, storedClaim, got)
				return fmt.Sprintf(`{"status":"success","homes":[%q],"expiresAt":%d,"recordRoute":{"mode":"named_homes","closedToPublic":false,"withheldHomes":[]}}`,
					home, claim.ExpiresAt), 1
			},
			echoes: map[string]string{"homes.*": home, "expiresAt": fmt.Sprint(claim.ExpiresAt)},
		}
	}
}

func logLeakDeviceFixture(method, path string) logLeakMessageFixture {
	return func(t *testing.T, srv *Server, s *testlog.Sentinels, _ *ec.PrivateKey, owner, _ string, success bool, _ *logLeakReadClock) logLeakMessageCase {
		home := "https://" + s.Path + ".example.org"
		store, err := push.Open(t.TempDir(), push.Limits{MaxPerOwner: 1, MaxTotal: 10})
		require.NoError(t, err)
		hub := push.NewHub(store, push.Options{})
		t.Cleanup(func() { require.NoError(t, hub.Close()) })
		srv.SetPush(hub)

		endpoint := home + "/" + s.Body
		payload := webDevice(t, s.Form, endpoint, map[string]any{"messageBox": s.Query}, nil)
		keys := payload["subscription"].(map[string]any)["keys"].(map[string]any)
		s.Upstream, s.Panic = keys["p256dh"].(string), keys["auth"].(string)
		scope := push.Scope{Kind: push.ScopeMessageBox, Name: s.Query}
		seed := push.Subscription{Owner: owner, DeviceID: s.Form, Endpoint: endpoint, Scope: scope}
		switch path {
		case "/registerDevice":
			if !success {
				seed.DeviceID = s.TxID
				require.NoError(t, store.Put(seed))
			}
			return logLeakMessageCase{
				payload: payload,
				failure: logLeakCodedError(429, "ERR_DEVICE_LIMIT", "This identity has reached its device limit."),
				success: func(string) (string, int) {
					rows := store.Match(owner, scope)
					require.Len(t, rows, 1, "device persisted by register")
					require.Equal(t, s.Form, rows[0].DeviceID)
					require.Equal(t, endpoint, rows[0].Endpoint)
					return fmt.Sprintf(`{"status":"success","deviceId":%q,"message":"Device registered."}`, s.Form), len(rows)
				},
				echoes: map[string]string{"deviceId": s.Form},
			}
		case "/unregisterDevice":
			if success {
				require.NoError(t, store.Put(seed))
			}
			return logLeakMessageCase{
				payload: map[string]string{"deviceId": s.Form},
				failure: logLeakCodedError(404, "ERR_DEVICE_NOT_FOUND", "No device with that ID belongs to this identity."),
				success: func(string) (string, int) {
					rows := store.List(owner)
					require.Empty(t, rows, "registered device removed")
					return fmt.Sprintf(`{"status":"success","deviceId":%q,"message":"Device unregistered."}`, s.Form), 1 - len(rows)
				},
				echoes: map[string]string{"deviceId": s.Form},
			}
		default:
			require.Equal(t, http.MethodGet, method)
			require.NoError(t, store.Put(seed))
			_, other, _ := newKeyWallet(t)
			decoy := seed
			decoy.Owner, decoy.DeviceID = other, "out-of-scope-device"
			require.NoError(t, store.Put(decoy))
			rows := store.List(owner)
			require.Len(t, rows, 1)
			var write logLeakFreshWrite
			freshOrigin := home
			createdAt := rows[0].CreatedAt
			echoes := map[string]string{"devices.*.deviceId": s.Form, "devices.*.scope.name": s.Query, "devices.*.endpointOrigin": home}
			if !success {
				srv.SetPush(nil)
			} else {
				write = func(value string) {
					freshOrigin = "https://" + s.Path + "." + value + ".example.org"
					seed.Endpoint = freshOrigin + "/" + s.Body
					require.NoError(t, store.Put(seed))
					stored := store.Match(owner, scope)
					require.Len(t, stored, 1)
					createdAt = stored[0].CreatedAt
					echoes["devices.*.endpointOrigin"] = freshOrigin
					echoes["devices.*.createdAt"] = fmt.Sprint(createdAt)
					s.RegisterExact("fresh device createdAt", echoes["devices.*.createdAt"])
				}
			}
			return logLeakMessageCase{
				failure:    admitPushDisabled,
				freshWrite: write,
				success: func(body string) (string, int) {
					require.NotContains(t, body, decoy.DeviceID)
					want := fmt.Sprintf(`{"status":"success","devices":[{"deviceId":%q,"platform":"web","scope":{"kind":"messageBox","name":%q},"createdAt":%d,"lastUsed":0,"endpointOrigin":%q}]}`,
						s.Form, s.Query, createdAt, freshOrigin)
					return want, logLeakResponseItems(t, body, "devices")
				},
				echoes: echoes,
			}
		}
	}
}

func logLeakResponseItems(t *testing.T, body, field string) int {
	t.Helper()
	var fields map[string]json.RawMessage
	require.NoError(t, json.Unmarshal([]byte(body), &fields))
	item := fields[field]
	if len(item) > 0 && item[0] == '[' {
		var rows []json.RawMessage
		require.NoError(t, json.Unmarshal(item, &rows))
		return len(rows)
	}
	if len(item) > 0 && item[0] == '{' {
		return 1
	}
	return 0
}
