package api

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/messaging"
	"github.com/BSVanon/Anvil/internal/testlog"
	authhttp "github.com/bsv-blockchain/go-sdk/auth/clients/authhttp"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/stretchr/testify/require"
)

type logLeakMessageCase struct {
	payload    any
	failure    logLeakResponseContract
	success    func(body string) (want string, calls int)
	freshWrite logLeakFreshWrite
	// Exact contract paths where an input is allowed in a successful response.
	echoes      map[string]string
	freshEchoes map[string]string
}

type logLeakMessageFixture func(*testing.T, *Server, *testlog.Sentinels, *ec.PrivateKey, string, string, bool, *logLeakReadClock) logLeakMessageCase

func logLeakMessageProbe(pattern string, method string, fixture logLeakMessageFixture) logLeakCountedProbe {
	return func(t *testing.T, checks *logLeakProbeChecks) {
		_, path, qualified := strings.Cut(pattern, " ")
		if !qualified {
			path = pattern
		}
		for _, variant := range []string{"success", "failure"} {
			checks.runStep(t, variant, variant != "success", func(t *testing.T) {
				id := "GT-7/" + pattern + "/" + method + "/" + variant
				s := testlog.For(id)
				capture := testlog.Start(t)
				member, owner, wallet := newKeyWallet(t)
				s.Address = owner
				_, home, _ := newKeyWallet(t)
				clock := &logLeakReadClock{now: time.Now}
				srv, node := buildTestServerBRC31(t, nil, func(store *messaging.Store, node string) MessagingPolicy {
					homes := messaging.NewPrivateHomeStore(store, messaging.PrivateHomeOptions{
						MaxMembers: 10, MaxTTL: 3600, AllowedHomes: []string{home, node}, Now: clock.read,
					})
					return MessagingPolicy{PrivateHomes: homes}
				})
				success := variant == "success"
				probe := fixture(t, srv, &s, member, owner, home, success, clock)
				handler := srv.Handler()
				if checks.wrapHandler != nil {
					handler = checks.wrapHandler(srv, handler)
				}
				headers := &logLeakSignedHeaders{path: path, t: t, sentinels: &s}
				client := authhttp.New(wallet, authhttp.WithoutLogging(), authhttp.WithHttpClientTransport(
					headers.wrap(adminHandlerTransport{handler: handler})))
				probe.freshWrite.beforeRequest()
				status, body, verified := directAdminFetchResponse(t, client, method, path+"?probe="+s.Query, probe.payload,
					map[string]string{"Content-Type": "application/json"})
				found := append(headers.findings(t, s, verified, node), s.InOutput(capture.Finish())...)
				found = append(found, logLeakTrailerFindings(s, headers.trailers)...)
				if !success {
					probe.failure.withHeaders(brc31Headers.header(false), logLeakAuthResponseHeaders...).check(t, status, headers.wire, body, s)
					checkLogLeak(t, id, append(found, s.Find("body", body)...))
					return
				}
				require.Equal(t, http.StatusOK, status, body)
				want, calls := probe.success(body)
				requireLogLeakJSONEq(t, want, body)
				raw := []byte(body)
				masked := bytes.Clone(raw)
				for _, echoes := range []map[string]string{probe.echoes, probe.freshEchoes} {
					for path, value := range echoes {
						maskLogLeakField(masked, raw, strings.Split(path, "."), value)
					}
				}
				checkLogLeak(t, id, append(found, s.Find("body", string(masked))...))
				require.Positive(t, calls)
				checks.success(t, headers.wire, calls)
			})
		}
	}
}

func logLeakSendMessage(t *testing.T, srv *Server, s *testlog.Sentinels, _ *ec.PrivateKey, owner, _ string, success bool, _ *logLeakReadClock) logLeakMessageCase {
	recipient := owner
	if !success {
		recipient = s.Panic
	}
	return logLeakMessageCase{
		payload: map[string]string{"recipient": recipient, "messageBox": s.Form, "body": s.Body},
		failure: logLeakCodedError(400, "ERR_INVALID_RECIPIENT_KEY", "Recipient must be a valid compressed secp256k1 public key."),
		success: func(string) (string, int) {
			rows, err := srv.msgStore.List(owner, s.Form)
			require.NoError(t, err)
			require.Len(t, rows, 1, "message persisted by send")
			require.Equal(t, owner, rows[0].Sender)
			require.Equal(t, owner, rows[0].Recipient)
			require.Equal(t, s.Form, rows[0].MessageBox)
			require.Equal(t, s.Body, rows[0].Body)
			return fmt.Sprintf(`{"status":"success","messageId":%q}`, rows[0].MessageID), len(rows)
		},
	}
}

func logLeakSeedMessage(t *testing.T, srv *Server, s *testlog.Sentinels, owner string) messaging.StoredMessage {
	t.Helper()
	msg := messaging.Message{MessageID: s.Path, Sender: owner, Recipient: owner, MessageBox: s.Form, Body: s.Body, Timestamp: time.Now().Unix()}
	id, err := srv.msgStore.Send(&msg, srv.identityPub)
	require.NoError(t, err)
	require.Equal(t, s.Path, id)
	return messaging.StoredMessage{Message: msg, AttestedBy: "local"}
}

func logLeakListMessages(t *testing.T, srv *Server, s *testlog.Sentinels, _ *ec.PrivateKey, owner, _ string, success bool, _ *logLeakReadClock) logLeakMessageCase {
	msg := logLeakSeedMessage(t, srv, s, owner)
	payload := map[string]any{"recipient": owner, "messageBox": s.Form}
	var fresh messaging.StoredMessage
	var write logLeakFreshWrite
	freshEchoes := map[string]string{}
	visits := 0
	if success {
		decoy := *s
		decoy.Path, decoy.Form = "out-of-scope-message", "other-box"
		logLeakSeedMessage(t, srv, &decoy, owner)
		// The store already uses this hook in its same-package tests. Install
		// it on this fixture alone, before it serves any list request.
		hook := reflect.ValueOf(srv.msgStore).Elem().FieldByName("onListIterate")
		require.Equal(t, reflect.TypeFor[func()](), hook.Type())
		target := (*func())(hook.Addr().UnsafePointer())
		*target = func() { visits++ }
		t.Cleanup(func() { *target = nil })
		write = func(value string) {
			seed := *s
			seed.Path = value
			fresh = logLeakSeedMessage(t, srv, &seed, owner)
			timestamp := fmt.Sprint(fresh.Timestamp)
			s.RegisterExact("fresh message ID", fresh.MessageID)
			s.RegisterExact("fresh message timestamp", timestamp)
			freshEchoes["messages.*.messageId"] = fresh.MessageID
			freshEchoes["messages.*.timestamp"] = timestamp
		}
	} else {
		require.NoError(t, srv.msgStore.Close())
	}
	return logLeakMessageCase{
		payload:     payload,
		failure:     logLeakCodedError(500, "ERR_INTERNAL", "An internal error has occurred."),
		freshWrite:  write,
		freshEchoes: freshEchoes,
		success: func(body string) (string, int) {
			raw, err := json.Marshal([]messaging.StoredMessage{msg, fresh})
			require.NoError(t, err)
			require.NotContains(t, body, "out-of-scope-message")
			require.Equal(t, 2, visits, "message store iterations")
			return fmt.Sprintf(`{"status":"success","messages":%s}`, raw), visits
		},
		echoes: map[string]string{
			"messages.*.messageId": s.Path, "messages.*.sender": owner, "messages.*.recipient": owner,
			"messages.*.messageBox": s.Form, "messages.*.body": s.Body,
		},
	}
}

func logLeakAcknowledgeMessage(t *testing.T, srv *Server, s *testlog.Sentinels, _ *ec.PrivateKey, owner, _ string, success bool, _ *logLeakReadClock) logLeakMessageCase {
	msg := logLeakSeedMessage(t, srv, s, owner)
	payload := map[string]any{"recipient": owner, "messageIds": []string{msg.MessageID}}
	if !success {
		require.NoError(t, srv.msgStore.Close())
	}
	return logLeakMessageCase{
		payload: payload,
		failure: logLeakCodedError(500, "ERR_INTERNAL", "An internal error has occurred."),
		success: func(string) (string, int) {
			rows, err := srv.msgStore.List(owner, s.Form)
			require.NoError(t, err)
			require.Empty(t, rows, "acknowledged message removed from inbox")
			return `{"status":"success","acknowledged":1}`, 1 - len(rows)
		},
	}
}

func logLeakMessageSession(t *testing.T, srv *Server, s *testlog.Sentinels, _ *ec.PrivateKey, owner, _ string, success bool, _ *logLeakReadClock) logLeakMessageCase {
	if !success {
		srv.msgSessions = nil
	}
	start := time.Now()
	return logLeakMessageCase{
		payload: map[string]string{"probe": s.Body},
		failure: logLeakPublicError(503, "messagebox sessions not enabled"),
		success: func(body string) (string, int) {
			end := time.Now()
			var reply struct {
				Token         string `json:"token"`
				ExpiresInSecs int    `json:"expiresInSecs"`
			}
			require.NoError(t, json.Unmarshal([]byte(body), &reply))
			require.Regexp(t, "^[0-9a-f]{64}$", reply.Token)
			who, ok := srv.msgSessions.resolve(reply.Token, end)
			require.True(t, ok)
			require.Equal(t, owner, who)
			require.GreaterOrEqual(t, reply.ExpiresInSecs, int((messageSessionTTL - end.Sub(start)).Seconds()))
			require.LessOrEqual(t, reply.ExpiresInSecs, int(messageSessionTTL.Seconds()))
			return fmt.Sprintf(`{"status":"success","token":%q,"expiresInSecs":%d}`, reply.Token, reply.ExpiresInSecs), len(srv.msgSessions.m)
		},
	}
}
