package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/BSVanon/Anvil/internal/envelope"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
)

type dataPage struct {
	Count     int `json:"count"`
	Envelopes []struct {
		Pubkey    string `json:"pubkey"`
		Timestamp int64  `json:"timestamp"`
	} `json:"envelopes"`
}

func getData(t *testing.T, srv *Server, query string, authed bool) (int, dataPage) {
	t.Helper()
	req := httptest.NewRequest("GET", "/data?"+query, nil)
	if authed {
		req.Header.Set("Authorization", "Bearer test-token")
	}
	w := httptest.NewRecorder()
	srv.Handler().ServeHTTP(w, req)
	var page dataPage
	_ = json.Unmarshal(w.Body.Bytes(), &page)
	return w.Code, page
}

// ingestSigned stores n durable envelopes signed by key at timestamps start+i.
func ingestSigned(t *testing.T, srv *Server, topic string, key *ec.PrivateKey, start int64, n int) {
	t.Helper()
	for i := 0; i < n; i++ {
		env := &envelope.Envelope{
			Type: "data", Topic: topic, Payload: fmt.Sprintf(`{"n":%d,"t":%d}`, i, start),
			Durable: true, Timestamp: start + int64(i),
		}
		env.Sign(key)
		if err := srv.envelopeStore.Ingest(env); err != nil {
			t.Fatal(err)
		}
	}
}

// The pubkey filter is applied before the limit, on the public path and the
// operator path: key B's only envelope is older than five of key A's, so a
// limit of 1 returns it only if the filter ran first.
func TestDataPubkeyFilterAppliesBeforeLimit(t *testing.T) {
	for _, authed := range []bool{false, true} {
		t.Run(fmt.Sprintf("authed=%v", authed), func(t *testing.T) {
			srv := testServer(t)
			keyA, _ := ec.NewPrivateKey()
			keyB, _ := ec.NewPrivateKey()
			keyC, _ := ec.NewPrivateKey()
			pubB := fmt.Sprintf("%x", keyB.PubKey().Compressed())
			pubC := fmt.Sprintf("%x", keyC.PubKey().Compressed())
			ingestSigned(t, srv, "test:pk", keyB, 1000, 1)
			ingestSigned(t, srv, "test:pk", keyC, 1500, 1)
			ingestSigned(t, srv, "test:pk", keyA, 2000, 5)

			code, page := getData(t, srv, "topic=test:pk&limit=1&pubkey="+pubB, authed)
			if code != 200 || page.Count != 1 || page.Envelopes[0].Pubkey != pubB {
				t.Fatalf("limit 1 with a filter = %d %+v (the filter must run before the limit)", code, page)
			}
			// No filter, same limit: the newest (key A) comes back, proving the
			// filter is what changed the answer.
			if _, page = getData(t, srv, "topic=test:pk&limit=1", authed); page.Count != 1 || page.Envelopes[0].Pubkey == pubB {
				t.Fatalf("unfiltered limit 1 = %+v", page)
			}
			// Repeated values and upper-case hex are accepted.
			code, page = getData(t, srv, "topic=test:pk&pubkey="+strings.ToUpper(pubB)+"&pubkey="+pubC, authed)
			if code != 200 || page.Count != 2 {
				t.Fatalf("two pubkeys = %d %+v", code, page)
			}
			for _, e := range page.Envelopes {
				if e.Pubkey != pubB && e.Pubkey != pubC {
					t.Fatalf("foreign pubkey in result: %s", e.Pubkey)
				}
			}
			// The filter composes with since.
			if _, page = getData(t, srv, "topic=test:pk&since=1200&pubkey="+pubB+"&pubkey="+pubC, authed); page.Count != 1 || page.Envelopes[0].Pubkey != pubC {
				t.Fatalf("since + pubkey = %+v", page)
			}
			// A key with nothing stored answers an empty page.
			other, _ := ec.NewPrivateKey()
			if code, page = getData(t, srv, fmt.Sprintf("topic=test:pk&pubkey=%x", other.PubKey().Compressed()), authed); code != 200 || page.Count != 0 {
				t.Fatalf("unknown key = %d %+v", code, page)
			}
		})
	}
}

func TestDataPubkeyFilterRefusesMalformedValues(t *testing.T) {
	srv := testServer(t)
	keyA, _ := ec.NewPrivateKey()
	good := fmt.Sprintf("%x", keyA.PubKey().Compressed())
	for _, q := range []string{"pubkey=abc", "pubkey=" + good + "&pubkey=zz", "pubkey=" + strings.Repeat("0", 66), "pubkey="} {
		for _, authed := range []bool{false, true} {
			if code, _ := getData(t, srv, "topic=test:pk&"+q, authed); code != http.StatusBadRequest {
				t.Fatalf("%q authed=%v = %d, want 400", q, authed, code)
			}
		}
	}
	many := "topic=test:pk"
	for i := 0; i < maxDataPubkeys+1; i++ {
		many += "&pubkey=" + good
	}
	if code, _ := getData(t, srv, many, false); code != http.StatusBadRequest {
		t.Fatalf("101 pubkeys = %d, want 400", code)
	}
}

// The public scan filters while it iterates: a match older than hundreds of
// other signers' envelopes is still found, with the response bounded by limit.
func TestDataPubkeyScanFindsMatchBehindManyOthers(t *testing.T) {
	srv := testServer(t)
	keyA, _ := ec.NewPrivateKey()
	keyB, _ := ec.NewPrivateKey()
	pubB := fmt.Sprintf("%x", keyB.PubKey().Compressed())
	ingestSigned(t, srv, "test:deep", keyB, 1000, 2)
	ingestSigned(t, srv, "test:deep", keyA, 5000, 300)
	code, page := getData(t, srv, "topic=test:deep&limit=1&pubkey="+pubB, false)
	if code != 200 || page.Count != 1 || page.Envelopes[0].Pubkey != pubB {
		t.Fatalf("deep match = %d %+v", code, page)
	}
}
