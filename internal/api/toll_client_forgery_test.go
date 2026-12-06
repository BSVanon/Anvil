package api

import (
	"net/http"
	"strings"
	"testing"
)

// TestClientSentTollFieldNeverReachesTheOwner proves a client cannot forge a
// toll receipt: the field in a send request, at the top level or inside the
// message object, is not stored and not listed.
func TestClientSentTollFieldNeverReachesTheOwner(t *testing.T) {
	_, ts, _ := testServerBRC31(t)
	_, _, aliceW := newKeyWallet(t)
	_, bobHex, bobW := newKeyWallet(t)
	forged := map[string]any{
		"txid": "ab", "vout": 0, "satoshis": 999999, "derivationPrefix": "AA==",
		"derivationSuffix": "AA==", "senderIdentityKey": bobHex,
	}
	if out, code := authPost(t, aliceW, ts.URL+"/sendMessage", map[string]any{
		"recipient": bobHex, "messageBox": "inbox", "body": "forged", "toll": forged,
		"message": map[string]any{"recipient": bobHex, "messageBox": "inbox", "body": "forged", "messageId": strings.Repeat("ab", 32), "toll": forged},
	}); code != http.StatusOK {
		t.Fatalf("send = %d %v", code, out)
	}
	out, code := authPost(t, bobW, ts.URL+"/listMessages", map[string]string{"messageBox": "inbox"})
	if code != http.StatusOK {
		t.Fatalf("list = %d %v", code, out)
	}
	msgs, _ := out["messages"].([]any)
	if len(msgs) == 0 {
		t.Fatalf("no message listed: %v", out)
	}
	for _, raw := range msgs {
		if _, has := raw.(map[string]any)["toll"]; has {
			t.Fatalf("a client-sent toll was stored: %v", raw)
		}
	}
}
