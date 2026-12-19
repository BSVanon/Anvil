package content

import (
	"net/http"
	"testing"
	"time"
)

// A refused request and a real miss share status, headers and body for the
// plain form and the ?seq= form, and neither body carries parse detail.
func TestRefusedAndMissingAnswerIdentically(t *testing.T) {
	a, plain, _ := gateTxs(t)
	open := newGateNode(t, a, plain)
	scoped := newGateNode(t, a, plain)
	at, pt := realTxid(a), realTxid(plain)
	open.s.SetVersions(&fakeVersions{versions: map[string][]string{}}, time.Minute)
	scoped.s.SetVersions(&fakeVersions{versions: map[string][]string{}}, time.Minute)
	scoped.s.SetServePolicy(ServeScoped, &gateIndex{})

	// Real miss on an unrestricted node: an output with no inscription.
	missPlain := open.get("/content/" + pt + "_0")
	if missPlain.Code != http.StatusNotFound || missPlain.Body.String() != "content not found\n" {
		t.Fatalf("plain miss = %d %q", missPlain.Code, missPlain.Body.String())
	}
	// Refused: a genuinely inscribed outpoint on a scoped node.
	sameReply(t, "plain refused", scoped.get("/content/"+at+"_0"), missPlain)
	sameReply(t, "plain refused, no vout", scoped.get("/content/"+at), missPlain)

	for _, form := range []string{"?seq=0", "?seq=-1"} {
		path := "/content/" + at + "_0" + form
		miss := open.get(path)
		if miss.Code != http.StatusNotFound {
			t.Fatalf("seq miss %s = %d %q", form, miss.Code, miss.Body.String())
		}
		sameReply(t, "seq refused "+form, scoped.get(path), miss)
	}
}
