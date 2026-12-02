package lookup

import (
	"testing"

	"github.com/BSVanon/Anvil/internal/overlay/declared"
	"github.com/bsv-blockchain/go-sdk/transaction"
)

func TestUnicodeFoldAndMultiAnyAll(t *testing.T) {
	rule := declared.Rule{Name: "features", Captures: declared.CaptureSet{
		{Name: "labels", Capture: declared.Capture{Type: "json_any"}},
		{Name: "word", Capture: declared.Capture{Type: "utf8"}},
	}}
	labels, word, mode := "by_labels", "by_word", "mode"
	any := "any"
	require := false
	declaration := &declared.Declaration{
		MemberMatch: declared.MemberMatchExact, Manager: "tm_features", Service: "ls_features",
		Admission: declared.Admission{Rules: []declared.Rule{rule}, SpentInputs: "remove"},
		Lookup: declared.Lookup{
			Record: []string{"labels", "word"},
			Indexes: []declared.Index{
				{Name: labels, Capture: "labels", Mode: "multi", Normalize: "none"},
				{Name: word, Capture: "word", Mode: "exact", Normalize: "none"},
			},
			Selectors: []declared.Selector{
				{Field: "labels", Type: "array", Index: &labels, Match: "exact", Multi: &any, MultiModeField: &mode,
					Presence: "present", Normalize: "none"},
				{Field: "word", Type: "string", Index: &word, Match: "unicode_equal_fold", Presence: "present", Normalize: "none"},
			},
			Combine: "and", RequireSelector: &require, UnknownFields: "refuse", Exclusive: [][]string{},
			Order: declared.Order{Mode: "primary_key"}, Legacy: declared.Legacy{Metadata: "omit"},
		},
	}
	db, _ := fixtureDB(t)
	defer db.Close()
	service := fixtureService(t, db, declaration, Options{})
	for _, object := range []string{
		`{"labels":["red","blue"],"word":"ſ"}`,
		`{"labels":["red"],"word":"x"}`,
		`{"labels":["blue"],"word":"S"}`,
	} {
		admitFixture(t, service, fixtureTx(t, object), 0)
	}
	tests := []struct {
		query string
		want  int
	}{
		{`{"labels":["red","blue"],"mode":"all"}`, 1},
		{`{"labels":["red","blue"],"mode":"any"}`, 3},
		{`{"word":"s"}`, 2},
		{`{"labels":["red"],"word":"s"}`, 1},
	}
	for _, test := range tests {
		answers, err := lookupFixture(t, service, test.query)
		if err != nil || len(answers) != test.want {
			t.Fatalf("query=%s answers=%v error=%v", test.query, answers, err)
		}
	}
}

func TestEveryOrderModeAndTie(t *testing.T) {
	t.Run("index byte order", func(t *testing.T) {
		declaration := fixtureDeclaration()
		index := "by_rank"
		declaration.Lookup.Indexes = append(declaration.Lookup.Indexes,
			declared.Index{Name: index, Capture: "rank", Mode: "exact", Normalize: "none"})
		declaration.Lookup.Order = declared.Order{Mode: "index", Index: &index, Tie: "primary_key_lex"}
		db, _ := fixtureDB(t)
		defer db.Close()
		service := fixtureService(t, db, declaration, Options{})
		ten := fixtureTx(t, `{"tag":"A","group":"x","rank":10}`)
		two := fixtureTx(t, `{"tag":"B","group":"x","rank":2}`)
		admitFixture(t, service, two, 0)
		admitFixture(t, service, ten, 0)
		answers, err := lookupFixture(t, service, `{}`)
		want := (&transaction.Outpoint{Txid: *ten.TxID(), Index: 0}).String()
		if err != nil || len(answers) != 2 || answers[0] != want {
			t.Fatalf("answers=%v error=%v", answers, err)
		}
	})

	for _, tie := range []string{"outpoint_display", "primary_key_lex"} {
		t.Run(tie, func(t *testing.T) {
			declaration := fixtureDeclaration()
			declaration.Lookup.Paging = nil
			declaration.Lookup.Order.Tie = tie
			db, _ := fixtureDB(t)
			defer db.Close()
			service := fixtureService(t, db, declaration, Options{})
			objects := make([]string, 11)
			for i := range objects {
				objects[i] = `{"tag":"A","group":"x","rank":1}`
			}
			tx := fixtureTx(t, objects...)
			admitFixture(t, service, tx, 10)
			admitFixture(t, service, tx, 2)
			answers, err := lookupFixture(t, service, `{}`)
			wantVout := uint32(2)
			if tie == "primary_key_lex" {
				wantVout = 10
			}
			want := (&transaction.Outpoint{Txid: *tx.TxID(), Index: wantVout}).String()
			if err != nil || len(answers) != 2 || answers[0] != want {
				t.Fatalf("answers=%v error=%v", answers, err)
			}
		})
	}
}
