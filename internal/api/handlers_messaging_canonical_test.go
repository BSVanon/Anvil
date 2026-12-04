package api

import (
	"encoding/hex"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/BSVanon/Anvil/internal/envelope"
	"github.com/BSVanon/Anvil/internal/gossip"
	"github.com/BSVanon/Anvil/internal/messaging"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	sdkwallet "github.com/bsv-blockchain/go-sdk/wallet"
)

func nestedSend(msg map[string]any, extra ...map[string]any) map[string]any {
	out := map[string]any{"message": msg}
	for _, e := range extra {
		for k, v := range e {
			out[k] = v
		}
	}
	return out
}

func newRecipients(t *testing.T, n int) []string {
	t.Helper()
	keys := make([]string, n)
	for i := range keys {
		_, keys[i], _ = newKeyWallet(t)
	}
	return keys
}

func TestCanonicalSendValidation(t *testing.T) {
	srv, _ := messageHandlerServer(t, messaging.Options{})
	rs := newRecipients(t, 3)
	ids := func(n int) []string {
		out := make([]string, n)
		for i := range out {
			out[i] = fmt.Sprintf("id-%d", i)
		}
		return out
	}
	many := make([]string, 101)
	manyIDs := make([]string, 101)
	for i := range many {
		many[i] = rs[0]
		manyIDs[i] = fmt.Sprintf("m-%d", i)
	}
	base := func(over map[string]any) map[string]any {
		m := map[string]any{"recipients": rs[:2], "messageBox": "box", "messageId": ids(2), "body": "hi"}
		for k, v := range over {
			if v == nil {
				delete(m, k)
			} else {
				m[k] = v
			}
		}
		return m
	}
	cases := []struct {
		name   string
		body   map[string]any
		status int
		code   string
	}{
		{"101 recipients", nestedSend(base(map[string]any{"recipients": many, "messageId": manyIDs})), 400, "ERR_TOO_MANY_RECIPIENTS"},
		{"0 recipients", nestedSend(base(map[string]any{"recipients": []string{}, "messageId": []string{}})), 400, "ERR_TOO_MANY_RECIPIENTS"},
		{"no recipient", nestedSend(base(map[string]any{"recipients": nil})), 400, "ERR_RECIPIENT_REQUIRED"},
		{"one id for two recipients", nestedSend(base(map[string]any{"messageId": "only-one"})), 400, "ERR_MESSAGEID_COUNT_MISMATCH"},
		{"three ids for two recipients", nestedSend(base(map[string]any{"messageId": ids(3)})), 400, "ERR_MESSAGEID_COUNT_MISMATCH"},
		{"no id", nestedSend(base(map[string]any{"messageId": nil})), 400, "ERR_MESSAGEID_REQUIRED"},
		{"blank id", nestedSend(base(map[string]any{"messageId": []string{"a", "  "}})), 400, "ERR_INVALID_MESSAGEID"},
		{"257-byte id", nestedSend(base(map[string]any{"messageId": []string{"a", strings.Repeat("x", 257)}})), 400, "ERR_INVALID_MESSAGEID"},
		{"id with a space", nestedSend(base(map[string]any{"messageId": []string{"a", "b c"}})), 400, "ERR_INVALID_MESSAGEID"},
		{"non-string id", nestedSend(base(map[string]any{"messageId": []any{"a", 7}})), 400, "ERR_INVALID_MESSAGEID"},
		{"bad recipient key", nestedSend(base(map[string]any{"recipients": []string{rs[0], "nope"}})), 400, "ERR_INVALID_RECIPIENT_KEY"},
		{"no box", nestedSend(base(map[string]any{"messageBox": nil})), 400, "ERR_INVALID_MESSAGEBOX"},
		{"empty body", nestedSend(base(map[string]any{"body": "  "})), 400, "ERR_INVALID_MESSAGE_BODY"},
		{"duplicate recipient in batch", nestedSend(base(map[string]any{"recipients": []string{rs[0], rs[0]}})), 400, "ERR_DUPLICATE_MESSAGE"},
		{"message is not an object", map[string]any{"message": "hi"}, 400, "ERR_MESSAGE_REQUIRED"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			response, body := callMessageHandler(t, srv.handleSendMessage, c.body)
			if response.Code != c.status || body["code"] != c.code || body["status"] != "error" {
				t.Fatalf("got %d %v, want %d %s", response.Code, body, c.status, c.code)
			}
			for _, r := range rs {
				if msgs, _ := srv.msgStore.List(r, "box"); len(msgs) != 0 {
					t.Fatalf("a refused send stored %d message(s) for %s", len(msgs), r[:8])
				}
			}
		})
	}
}

func TestCanonicalSendResponseAndStoredID(t *testing.T) {
	srv, _ := messageHandlerServer(t, messaging.Options{})
	rs := newRecipients(t, 3)
	response, body := callMessageHandler(t, srv.handleSendMessage, nestedSend(map[string]any{
		"recipients": rs, "messageBox": "box", "messageId": []string{"a1", "a2", "a3"}, "body": "hello",
	}))
	if response.Code != http.StatusOK || body["status"] != "success" {
		t.Fatalf("send = %d %v", response.Code, body)
	}
	if body["message"] != "Your message has been sent to 3 recipient(s)." {
		t.Fatalf("message = %v", body["message"])
	}
	results, _ := body["results"].([]any)
	if len(results) != 3 {
		t.Fatalf("results = %v", body["results"])
	}
	for i, r := range results {
		row := r.(map[string]any)
		if row["recipient"] != rs[i] || row["messageId"] != fmt.Sprintf("a%d", i+1) {
			t.Fatalf("result %d = %v", i, row)
		}
		msgs, _ := srv.msgStore.List(rs[i], "box")
		if len(msgs) != 1 || msgs[0].MessageID != fmt.Sprintf("a%d", i+1) || msgs[0].Body != "hello" {
			t.Fatalf("stored for recipient %d = %+v", i, msgs)
		}
	}

	// A single recipient as a string, and a single id as a string.
	response, body = callMessageHandler(t, srv.handleSendMessage, nestedSend(map[string]any{
		"recipient": rs[0], "messageBox": "box", "messageId": "solo", "body": "one",
	}))
	if response.Code != http.StatusOK || body["message"] != "Your message has been sent to 1 recipient(s)." {
		t.Fatalf("single send = %d %v", response.Code, body)
	}
}

func TestCanonicalSendDuplicateIDs(t *testing.T) {
	srv, _ := messageHandlerServer(t, messaging.Options{})
	rs := newRecipients(t, 2)
	send := func(recipient, id, body string) (int, map[string]any) {
		response, resp := callMessageHandler(t, srv.handleSendMessage, nestedSend(map[string]any{
			"recipient": recipient, "messageBox": "box", "messageId": id, "body": body,
		}))
		return response.Code, resp
	}
	if code, body := send(rs[0], "same", "x"); code != 200 {
		t.Fatalf("first send = %d %v", code, body)
	}
	// The same slot with a different message is a duplicate.
	if code, body := send(rs[0], "same", "other"); code != 400 || body["code"] != "ERR_DUPLICATE_MESSAGE" {
		t.Fatalf("different body, same slot = %d %v", code, body)
	}
	// An identical resend still held counts as delivered: no second copy.
	if code, body := send(rs[0], "same", "x"); code != 200 {
		t.Fatalf("identical resend = %d %v", code, body)
	}
	if code, body := send(rs[1], "same", "x"); code != 200 {
		t.Fatalf("the same id to a different recipient = %d %v", code, body)
	}
	if msgs, _ := srv.msgStore.List(rs[0], "box"); len(msgs) != 1 {
		t.Fatalf("recipient 0 holds %d copies", len(msgs))
	}

	// A batch with a taken id and a different message stores nothing.
	fresh := newRecipients(t, 1)
	response, body := callMessageHandler(t, srv.handleSendMessage, nestedSend(map[string]any{
		"recipients": []string{fresh[0], rs[0]}, "messageBox": "box", "messageId": []string{"n1", "same"}, "body": "changed",
	}))
	if response.Code != 400 || body["code"] != "ERR_DUPLICATE_MESSAGE" {
		t.Fatalf("batch with a taken id = %d %v", response.Code, body)
	}
	if msgs, _ := srv.msgStore.List(fresh[0], "box"); len(msgs) != 0 {
		t.Fatal("a refused batch stored a copy")
	}

	// After the recipient acknowledges, a fresh send of the id is accepted,
	// as the canonical server accepts it after its delete-on-ack.
	if _, err := srv.msgStore.Acknowledge(rs[0], []string{"same"}); err != nil {
		t.Fatal(err)
	}
	if code, body := send(rs[0], "same", "again"); code != 200 {
		t.Fatalf("resend after acknowledge = %d %v", code, body)
	}
	if msgs, _ := srv.msgStore.List(rs[0], "box"); len(msgs) != 1 || msgs[0].Body != "again" {
		t.Fatalf("after the resend: %+v", msgs)
	}
}

func TestFlatSendUnchanged(t *testing.T) {
	srv, _ := messageHandlerServer(t, messaging.Options{})
	rs := newRecipients(t, 1)
	response, body := callMessageHandler(t, srv.handleSendMessage, map[string]string{
		"recipient": rs[0], "messageBox": "box", "body": "flat",
	})
	if response.Code != http.StatusOK || body["status"] != "success" {
		t.Fatalf("flat send = %d %v", response.Code, body)
	}
	id, _ := body["messageId"].(string)
	if !messaging.IsV2MessageID(id) || len(body) != 2 {
		t.Fatalf("flat response must stay {status, messageId} with a generated id: %v", body)
	}
	if _, has := body["results"]; has {
		t.Fatal("flat response gained results")
	}
	msgs, _ := srv.msgStore.List(rs[0], "box")
	if len(msgs) != 1 || msgs[0].MessageID != id {
		t.Fatalf("stored = %+v", msgs)
	}
}

// Mixed Home and forward recipients in one batch: the Home copy is stored and
// never forwarded; the unadvertised and elsewhere copies are stored and cross
// a real mesh peer under the client's ids, including an id that looks like a
// derived one.
func TestCanonicalSendMixedHomeAndForward(t *testing.T) {
	hubEnv, err := envelope.NewStore(t.TempDir(), 3600, 65536)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = hubEnv.Close() })
	hubKey, err := ec.NewPrivateKey()
	if err != nil {
		t.Fatal(err)
	}
	gossipHub := gossip.NewManager(gossip.ManagerConfig{
		Wallet: sdkwallet.NewTestWalletForRandomKey(t), Store: hubEnv,
		LocalInterests: []string{""}, MaxSeen: 100, IdentityKey: hubKey,
	})
	t.Cleanup(func() { gossipHub.Stop() })
	ts := newMeshServer(t, gossipHub)

	peerEnv, err := envelope.NewStore(t.TempDir(), 3600, 65536)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = peerEnv.Close() })
	peerMsgStore, err := messaging.NewStore(t.TempDir(), messaging.Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = peerMsgStore.Close() })
	peerMgr := gossip.NewManager(gossip.ManagerConfig{
		Wallet: sdkwallet.NewTestWalletForRandomKey(t), Store: peerEnv,
		LocalInterests: []string{""}, MaxSeen: 100,
	})
	peerMgr.SetMsgStore(peerMsgStore)
	t.Cleanup(func() { peerMgr.Stop() })
	if err := peerMgr.ConnectPeer(t.Context(), "ws"+ts[len("http"):]); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the peer to connect", func() bool { return gossipHub.PeerCount() == 1 })

	srv, _ := messageHandlerServer(t, messaging.Options{})
	srv.identityPub = hex.EncodeToString(hubKey.PubKey().Compressed())
	srv.gossipMgr = gossipHub
	srv.messagingPolicy.ForwardCopyTTLSeconds = apiTTLPtr(86400)
	rs := newRecipients(t, 3)
	home, elsewhere := rs[0], rs[2]
	srv.messagingPolicy.Home = fixedStatesHomeResolver{
		homeRecipient: home, unadvertisedState: messaging.Unadvertised, elsewhereRecipient: elsewhere,
	}
	hexLike := strings.Repeat("ab", 32)
	response, body := callMessageHandler(t, srv.handleSendMessage, nestedSend(map[string]any{
		"recipients": rs, "messageBox": "box", "messageId": []string{"home-id", hexLike, "else-id"}, "body": "mixed",
	}))
	if response.Code != http.StatusOK {
		t.Fatalf("mixed send = %d %v", response.Code, body)
	}
	waitFor(t, "both forwarded copies to arrive", func() bool {
		a, _ := peerMsgStore.List(rs[1], "box")
		b, _ := peerMsgStore.List(rs[2], "box")
		return len(a) == 1 && len(b) == 1
	})

	for i, id := range []string{"home-id", hexLike, "else-id"} {
		if msgs, _ := srv.msgStore.List(rs[i], "box"); len(msgs) != 1 || msgs[0].MessageID != id {
			t.Fatalf("local copy for recipient %d = %+v", i, msgs)
		}
	}
	if msgs, _ := peerMsgStore.List(home, "box"); len(msgs) != 0 {
		t.Fatalf("the Home copy was forwarded: %+v", msgs)
	}
	for i, id := range map[int]string{1: hexLike, 2: "else-id"} {
		msgs, _ := peerMsgStore.List(rs[i], "box")
		if len(msgs) != 1 || msgs[0].MessageID != id {
			t.Fatalf("the peer's copy for recipient %d = %+v", i, msgs)
		}
	}
}

func TestMessageQuoteShapes(t *testing.T) {
	_, ts, _ := testServerBRC31(t)
	_, _, w := newKeyWallet(t)
	rs := newRecipients(t, 3)

	out, code, header := authGet(t, w, ts.URL+"/permissions/quote?messageBox=box&recipient="+rs[0])
	if code != 200 || out["status"] != "success" {
		t.Fatalf("single quote = %d %v", code, out)
	}
	quote, _ := out["quote"].(map[string]any)
	if quote["deliveryFee"] != float64(0) || quote["recipientFee"] != float64(0) {
		t.Fatalf("single quote fees = %v", quote)
	}
	if header == "" {
		t.Fatal("the reply must carry x-bsv-auth-identity-key")
	}

	out, code, _ = authGet(t, w, ts.URL+"/permissions/quote?messageBox=box&recipient="+rs[0]+"&recipient="+rs[1]+"&recipient="+rs[2])
	if code != 200 {
		t.Fatalf("multi quote = %d %v", code, out)
	}
	rows, _ := out["quotesByRecipient"].([]any)
	if len(rows) != 3 {
		t.Fatalf("quotesByRecipient = %v", out["quotesByRecipient"])
	}
	for i, r := range rows {
		row := r.(map[string]any)
		if row["recipient"] != rs[i] || row["messageBox"] != "box" || row["deliveryFee"] != float64(0) ||
			row["recipientFee"] != float64(0) || row["status"] != "always_allow" {
			t.Fatalf("row %d = %v", i, row)
		}
	}
	if blocked, ok := out["blockedRecipients"].([]any); !ok || len(blocked) != 0 {
		t.Fatalf("blockedRecipients = %v", out["blockedRecipients"])
	}
	totals, _ := out["totals"].(map[string]any)
	if totals["deliveryFees"] != float64(0) || totals["recipientFees"] != float64(0) || totals["totalForPayableRecipients"] != float64(0) {
		t.Fatalf("totals = %v", totals)
	}

	for _, c := range []struct{ query, code string }{
		{"recipient=" + rs[0], "ERR_MISSING_PARAMETERS"},
		{"messageBox=box", "ERR_MISSING_PARAMETERS"},
		{"messageBox=%20&recipient=" + rs[0], "ERR_INVALID_MESSAGE_BOX"},
		{"messageBox=box&recipient=" + rs[0] + "&recipient=zz", "ERR_INVALID_PUBLIC_KEY"},
	} {
		out, code, _ = authGet(t, w, ts.URL+"/permissions/quote?"+c.query)
		if code != 400 || out["code"] != c.code {
			t.Fatalf("%s = %d %v, want %s", c.query, code, out, c.code)
		}
	}
	var q strings.Builder
	q.WriteString("messageBox=box")
	for i := 0; i < 101; i++ {
		q.WriteString("&recipient=" + rs[0])
	}
	out, code, _ = authGet(t, w, ts.URL+"/permissions/quote?"+q.String())
	if code != 400 || out["code"] != "ERR_TOO_MANY_RECIPIENTS" {
		t.Fatalf("101 recipients = %d %v", code, out)
	}
}

func TestMessageQuoteAnswersPreflightAndRefusesUnauthenticated(t *testing.T) {
	_, ts, _ := testServerBRC31(t)
	req, _ := http.NewRequest(http.MethodOptions, ts.URL+"/permissions/quote", nil)
	req.Header.Set("Origin", "https://app.example")
	req.Header.Set("Access-Control-Request-Method", "GET")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode >= 300 || resp.Header.Get("Access-Control-Allow-Origin") == "" {
		t.Fatalf("preflight = %d, allow-origin %q", resp.StatusCode, resp.Header.Get("Access-Control-Allow-Origin"))
	}
	resp, err = http.Get(ts.URL + "/permissions/quote?messageBox=box&recipient=x")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unauthenticated quote = %d, want 401", resp.StatusCode)
	}
}

func TestCanonicalSendOverBRC31AndStockListAck(t *testing.T) {
	_, ts, _ := testServerBRC31(t)
	_, _, aliceW := newKeyWallet(t)
	_, bobHex, bobW := newKeyWallet(t)
	_, carolHex, carolW := newKeyWallet(t)
	out, code := authPost(t, aliceW, ts.URL+"/sendMessage", nestedSend(map[string]any{
		"recipients": []string{bobHex, carolHex}, "messageBox": "box", "messageId": []string{"b-1", "c-1"}, "body": "hey",
	}))
	if code != 200 || out["status"] != "success" {
		t.Fatalf("send = %d %v", code, out)
	}
	for _, c := range []struct {
		w  sdkwallet.Interface
		id string
	}{{bobW, "b-1"}, {carolW, "c-1"}} {
		out, code = authPost(t, c.w, ts.URL+"/listMessages", map[string]any{"messageBox": "box"})
		msgs, _ := out["messages"].([]any)
		if code != 200 || len(msgs) != 1 || msgs[0].(map[string]any)["messageId"] != c.id {
			t.Fatalf("list = %d %v", code, out)
		}
		out, code = authPost(t, c.w, ts.URL+"/acknowledgeMessage", map[string]any{"messageIds": []string{c.id}})
		if code != 200 || out["acknowledged"] != float64(1) {
			t.Fatalf("ack = %d %v", code, out)
		}
	}
}
