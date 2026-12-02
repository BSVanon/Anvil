package lookup

import (
	"encoding/json"
	"errors"
	"fmt"
	"testing"

	"github.com/BSVanon/Anvil/internal/overlay/declared"
	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/syndtr/goleveldb/leveldb"
)

const sparseToken = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa_0"

func TestSparseIndexProbeAndCandidateCap(t *testing.T) {
	tests := []struct {
		name    string
		matches int
		want    int
		broad   bool
	}{
		{name: "sparse", matches: 3, want: 3},
		{name: "dense", matches: maxCandidates + 1, broad: true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			declaration := sparseDeclaration()
			db, _ := fixtureDB(t)
			defer db.Close()
			service := fixtureService(t, db, declaration, Options{})
			seedGeneratedCaptures(t, service, maxCandidates+1, test.matches)
			answers, err := lookupFixture(t, service, `{"tokenId":"AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA_0"}`)
			if test.broad {
				var refusal *Error
				if !errors.As(err, &refusal) || refusal.Code != CodeQueryTooBroad {
					t.Fatalf("error=%v", err)
				}
				return
			}
			if err != nil || len(answers) != test.want {
				t.Fatalf("answers=%d error=%v", len(answers), err)
			}
		})
	}
}

func TestCandidateBudgetCountsAcrossExactProbes(t *testing.T) {
	declaration := fixtureDeclaration()
	db, _ := fixtureDB(t)
	defer db.Close()
	service := fixtureService(t, db, declaration, Options{})
	seedFixtureCaptures(t, service, maxCandidates+1)

	assertBroad := func(query string) int {
		t.Helper()
		fetches := 0
		service.testCandidateFetched = func() { fetches++ }
		_, err := lookupFixture(t, service, query)
		var refusal *Error
		if !errors.As(err, &refusal) || refusal.Code != CodeQueryTooBroad {
			t.Fatalf("query=%s error=%v", query, err)
		}
		if fetches > maxCandidates+1 {
			t.Fatalf("query=%s fetched=%d", query, fetches)
		}
		return fetches
	}

	assertBroad(`{"tag":"same","group":"missing"}`)
	if fetches := assertBroad(`{"tag":"same"}`); fetches != maxCandidates+1 {
		t.Fatalf("single probe fetched=%d", fetches)
	}

	last, err := chainhash.NewHashFromHex(fmt.Sprintf("%064x", maxCandidates+1))
	if err != nil {
		t.Fatal(err)
	}
	if err := service.remove(&transaction.Outpoint{Txid: *last, Index: 0}); err != nil {
		t.Fatal(err)
	}
	fetches := 0
	service.testCandidateFetched = func() { fetches++ }
	answers, err := lookupFixture(t, service, `{"tag":"same"}`)
	if err != nil || len(answers) != int(declaration.Lookup.Paging.Default) || fetches != maxCandidates {
		t.Fatalf("100000 candidates: answers=%d fetched=%d error=%v", len(answers), fetches, err)
	}
}

func sparseDeclaration() *declared.Declaration {
	rule := declared.Rule{Name: "sparse", Captures: declared.CaptureSet{
		{Name: "token", Capture: declared.Capture{Type: "utf8", Optional: true}},
	}}
	indexName := "by_token"
	require := true
	return &declared.Declaration{
		MemberMatch: declared.MemberMatchExact, Manager: "tm_sparse", Service: "ls_sparse",
		Admission: declared.Admission{Rules: []declared.Rule{rule}, SpentInputs: "remove"},
		Lookup: declared.Lookup{
			Record:  []string{"token"},
			Indexes: []declared.Index{{Name: indexName, Capture: "token", Mode: "lower", Normalize: "ascii_lower"}},
			Selectors: []declared.Selector{{Field: "tokenId", Type: "string", Index: &indexName, Match: "exact",
				Presence: "nonempty", Normalize: "ascii_lower"}},
			Combine: "and", RequireSelector: &require, UnknownFields: "refuse", Exclusive: [][]string{},
			Order: declared.Order{Mode: "primary_key"}, Legacy: declared.Legacy{Metadata: "omit"},
		},
	}
}

func seedGeneratedCaptures(t *testing.T, service *LookupService, count, matches int) {
	t.Helper()
	rule := service.declaration.Admission.Rules[0]
	matching, err := declared.BuildCaptures(rule, []declared.CaptureInput{{Present: true, Raw: []byte(sparseToken)}})
	if err != nil {
		t.Fatal(err)
	}
	absent, err := declared.BuildCaptures(rule, []declared.CaptureInput{{}})
	if err != nil {
		t.Fatal(err)
	}
	batch := new(leveldb.Batch)
	for i := 0; i < count; i++ {
		captures := absent
		if i < matches {
			captures = matching
		}
		appendGeneratedRecord(t, batch, service, i, captures)
	}
	if err := service.db.Write(batch, nil); err != nil {
		t.Fatal(err)
	}
}

func seedFixtureCaptures(t *testing.T, service *LookupService, count int) {
	t.Helper()
	captures, err := declared.BuildCaptures(service.declaration.Admission.Rules[0], []declared.CaptureInput{
		{Present: true, Raw: []byte("same")},
		{Present: true, Raw: []byte("x")},
		{Present: true, Raw: []byte("1")},
		{},
	})
	if err != nil {
		t.Fatal(err)
	}
	batch := new(leveldb.Batch)
	for i := 0; i < count; i++ {
		appendGeneratedRecord(t, batch, service, i, captures)
	}
	if err := service.db.Write(batch, nil); err != nil {
		t.Fatal(err)
	}
}

func appendGeneratedRecord(t *testing.T, batch *leveldb.Batch, service *LookupService, i int, captures declared.Captures) {
	t.Helper()
	record := storedRecord{}
	for _, name := range service.storedCaptureNames() {
		value, present := captures.Get(name)
		record.Captures = append(record.Captures, storedCapture{Name: name, Present: present, Value: value})
	}
	entries, err := declared.IndexEntries(*service.declaration, captures)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		record.Indexes = append(record.Indexes, storedIndex{Name: entry.Index, Key: entry.Key})
	}
	encoded, err := json.Marshal(record)
	if err != nil {
		t.Fatal(err)
	}
	txid, err := chainhash.NewHashFromHex(fmt.Sprintf("%064x", i+1))
	if err != nil {
		t.Fatal(err)
	}
	primary := service.primaryKey(*txid, 0)
	batch.Put(primary, encoded)
	for _, index := range record.Indexes {
		batch.Put(service.secondaryKey(index.Name, index.Key, primary), primary)
	}
}
