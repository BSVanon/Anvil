package lookup

import (
	"errors"
	"sort"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/overlay/declared"
	"github.com/bsv-blockchain/go-sdk/transaction"
)

func TestQueryPrecedence(t *testing.T) {
	tests := []struct {
		name    string
		mutate  func(*declared.Declaration)
		query   string
		want    int
		wantErr Code
	}{
		{name: "and", query: `{"tag":"alpha","group":"one"}`, want: 1},
		{name: "first", mutate: func(d *declared.Declaration) { d.Lookup.Combine = "first" }, query: `{"tag":"alpha","group":"two"}`, want: 1},
		{name: "first group", mutate: func(d *declared.Declaration) {
			group := "asset"
			d.Lookup.Selectors[0].FirstGroup, d.Lookup.Selectors[1].FirstGroup = &group, &group
		}, query: `{"tag":"alpha","group":"two"}`, want: 1},
		{name: "exclusive", mutate: func(d *declared.Declaration) {
			d.Lookup.Exclusive = [][]string{{"tag", "group"}}
		}, query: `{"tag":"alpha","group":"one"}`, wantErr: CodeInvalidQuery},
		{name: "list bypass", mutate: func(d *declared.Declaration) {
			d.Lookup.ListAll = &declared.ListAll{Field: "list", Value: "all", Mode: "bypass"}
			required := true
			d.Lookup.RequireSelector = &required
		}, query: `{"list":"all","tag":"missing"}`, want: 2},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			declaration := fixtureDeclaration()
			if test.mutate != nil {
				test.mutate(declaration)
			}
			db, _ := fixtureDB(t)
			defer db.Close()
			service := fixtureService(t, db, declaration, Options{})
			admitFixture(t, service, fixtureTx(t, `{"tag":"Alpha","group":"one","rank":1}`), 0)
			admitFixture(t, service, fixtureTx(t, `{"tag":"Beta","group":"two","rank":2}`), 0)
			got, err := lookupFixture(t, service, test.query)
			if test.wantErr != "" {
				var refusal *Error
				if !errors.As(err, &refusal) || refusal.Code != test.wantErr {
					t.Fatalf("error=%v", err)
				}
				return
			}
			if err != nil || len(got) != test.want {
				t.Fatalf("answers=%v error=%v", got, err)
			}
		})
	}
}

func TestOrderingTiesPagingAndExpiry(t *testing.T) {
	declaration := fixtureDeclaration()
	declaration.Lookup.HideExpired = &declared.HideExpired{Capture: "expiry", Unit: "unix_seconds"}
	declaration.Lookup.OrderField = &declared.OrderField{Field: "order", Values: map[string]string{
		"old": "admitted_asc", "key": "primary_key",
	}}
	db, _ := fixtureDB(t)
	defer db.Close()
	service := fixtureService(t, db, declaration, Options{Now: func() time.Time { return time.Unix(50, 0) }})
	tx := fixtureTx(t,
		`{"tag":"A","group":"x","rank":1,"expiry":100}`,
		`{"tag":"B","group":"x","rank":2,"expiry":100}`,
		`{"tag":"C","group":"x","rank":3,"expiry":40}`,
	)
	extractor := fixtureExtractor{rule: declaration.Admission.Rules[0]}
	times := []int64{20, 10, 30}
	for vout := range tx.Outputs {
		captures, _, err := extractor.Extract(t.Context(), tx, uint32(vout))
		if err != nil {
			t.Fatal(err)
		}
		if err := service.storeCaptures(tx.TxID(), uint32(vout), captures, &times[vout]); err != nil {
			t.Fatal(err)
		}
	}
	newest, err := lookupFixture(t, service, `{"limit":1,"offset":1}`)
	wantSecond := (&transaction.Outpoint{Txid: *tx.TxID(), Index: 1}).String()
	if err != nil || len(newest) != 1 || newest[0] != wantSecond {
		t.Fatalf("paged newest=%v error=%v", newest, err)
	}
	oldest, err := lookupFixture(t, service, `{"order":"old","limit":10}`)
	if err != nil || len(oldest) != 2 || oldest[0] != wantSecond {
		t.Fatalf("oldest=%v error=%v", oldest, err)
	}
	primary, err := lookupFixture(t, service, `{"order":"key","limit":10}`)
	if err != nil || len(primary) != 2 || !sort.StringsAreSorted(primary) {
		t.Fatalf("primary=%v error=%v", primary, err)
	}
}

func TestMemberRuleAndPagingPolicies(t *testing.T) {
	declaration := fixtureDeclaration()
	declaration.MemberMatch = declared.MemberMatchCaseFold
	db, _ := fixtureDB(t)
	defer db.Close()
	service := fixtureService(t, db, declaration, Options{})
	admitFixture(t, service, fixtureTx(t, `{"tag":"Alpha","group":"one","rank":1}`), 0)
	admitFixture(t, service, fixtureTx(t, `{"tag":"Beta","group":"two","rank":2}`), 0)
	tests := []struct {
		name    string
		query   string
		want    int
		invalid bool
	}{
		{name: "folded member", query: `{"TAG":"alpha"}`, want: 1},
		{name: "last folded member wins", query: `{"tag":"beta","TAG":"alpha"}`, want: 1},
		{name: "null keeps string", query: `{"tag":"alpha","TAG":null}`, want: 1},
		{name: "wrong kind remains malformed", query: `{"tag":5,"tag":"alpha"}`, invalid: true},
		{name: "null limit is absent", query: `{"limit":null}`, want: 2},
		{name: "fractional limit", query: `{"limit":5.0}`, invalid: true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			answers, err := lookupFixture(t, service, test.query)
			if test.invalid {
				var refusal *Error
				if !errors.As(err, &refusal) || refusal.Code != CodeInvalidQuery {
					t.Fatalf("error=%v", err)
				}
				return
			}
			if err != nil || len(answers) != test.want {
				t.Fatalf("answers=%v error=%v", answers, err)
			}
		})
	}

	declaration.Lookup.Paging.Coerce = "clamp"
	clamped := fixtureService(t, db, declaration, Options{Namespace: "clamped"})
	admitFixture(t, clamped, fixtureTx(t, `{"tag":"Alpha","group":"one","rank":1}`), 0)
	answers, err := lookupFixture(t, clamped, `{"limit":999,"offset":-1}`)
	if err != nil || len(answers) != 1 {
		t.Fatalf("clamped answers=%v error=%v", answers, err)
	}
}
