package lookup

import (
	"errors"
	"testing"
)

func FuzzLookupQueries(f *testing.F) {
	for _, seed := range []string{"", "null", `{}`, `{"tag":"a"}`, `{"limit":1}`, `[1]`, `{`} {
		f.Add([]byte(seed))
	}
	db, _ := fixtureDB(f)
	f.Cleanup(func() { _ = db.Close() })
	service := fixtureService(f, db, fixtureDeclaration(), Options{})
	admitFixture(f, service, fixtureTx(f, `{"tag":"A","group":"x","rank":1}`), 0)
	f.Fuzz(func(t *testing.T, body []byte) {
		_, err := lookupFixture(t, service, string(body))
		if err == nil {
			return
		}
		var refusal *Error
		if !errors.As(err, &refusal) {
			t.Fatalf("non-refusal error: %v", err)
		}
		if refusal.Code != CodeInvalidQuery && refusal.Code != CodeQueryTooBroad {
			t.Fatalf("refusal code=%s", refusal.Code)
		}
		want := "query is invalid"
		if refusal.Code == CodeQueryTooBroad {
			want = "query exceeds the candidate limit"
		}
		if refusal.Message != want {
			t.Fatalf("message=%q", refusal.Message)
		}
	})
}
