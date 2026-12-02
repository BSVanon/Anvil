package lookups

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/overlay/declared/differential"
	"github.com/bsv-blockchain/go-sdk/overlay/lookup"
	"github.com/syndtr/goleveldb/leveldb"
)

type migrationSparseRecorded struct {
	Schema          int `json:"schema"`
	Records         int `json:"records"`
	MatchingRecords int `json:"matching_records"`
	Compiled        struct {
		Listing migrationLiveRecordedAnswer `json:"listing"`
		Vault   migrationLiveRecordedAnswer `json:"vault"`
	} `json:"compiled"`
}

func migrationSparseMetadata(t *testing.T, pair queryPair, file *differential.File) (json.RawMessage, json.RawMessage, string) {
	t.Helper()
	metadata := recordMetadata(t, pair, file)
	var matching, nonmatching json.RawMessage
	var token string
	for _, record := range file.Records {
		item := metadata[record.ID]
		var entry struct {
			TokenID string `json:"tokenId"`
		}
		if err := json.Unmarshal(item, &entry); err != nil {
			t.Fatal(err)
		}
		if entry.TokenID == "" {
			continue
		}
		if token == "" {
			token, matching = entry.TokenID, item
		} else if entry.TokenID != token {
			return matching, item, token
		}
	}
	t.Fatal("golden records do not contain two token ids")
	return nil, nonmatching, ""
}

func migrationSparseCompiledStore(t *testing.T, pair queryPair, matching, nonmatching json.RawMessage, records, matches int) (*leveldb.DB, time.Duration) {
	t.Helper()
	started := time.Now()
	db := newLookupDB(t)
	stored := make([][]byte, 2)
	for i, metadata := range []json.RawMessage{matching, nonmatching} {
		scratch := recordOutpoint(t, fmt.Sprintf("%064x", i), 0)
		if err := pair.open(db).BackfillFromLegacyMetadata(scratch, metadata); err != nil {
			t.Fatal(err)
		}
		key := itemKey(pair.prefix, &scratch.Txid, 0)
		body, err := db.Get(key, nil)
		if err != nil {
			t.Fatal(err)
		}
		stored[i] = append([]byte(nil), body...)
		if err := db.Delete(key, nil); err != nil {
			t.Fatal(err)
		}
	}
	batch := new(leveldb.Batch)
	for i := 1; i <= records; i++ {
		body := stored[1]
		if i <= matches {
			body = stored[0]
		}
		batch.Put([]byte(pair.prefix+fmt.Sprintf("%064x:0", i)), body)
		if batch.Len() == 10000 || i == records {
			if err := db.Write(batch, nil); err != nil {
				t.Fatal(err)
			}
			batch.Reset()
		}
	}
	return db, time.Since(started)
}

func migrationSparseCompiledAnswer(t testing.TB, pair queryPair, db *leveldb.DB, token string) (migrationLiveRecordedAnswer, time.Duration) {
	t.Helper()
	started := time.Now()
	body, _ := json.Marshal(map[string]string{"tokenId": token})
	answer, err := pair.open(db).Lookup(context.Background(), &lookup.LookupQuestion{Service: pair.service, Query: body})
	if err != nil {
		t.Fatal(err)
	}
	ordered := migrationLiveAnswerOutpoints(answer)
	encoded, _ := json.Marshal(ordered)
	digest := fmt.Sprintf("%x", sha256Bytes(encoded))
	return migrationLiveRecordedAnswer{Count: len(ordered), SHA256: digest}, time.Since(started)
}

func sha256Bytes(value []byte) [32]byte {
	return sha256.Sum256(value)
}

func TestCompiledMigrationSparseTokenAnswersMatchRecordedConstants_DELETE_WITH_COMPILED(t *testing.T) {
	var recorded migrationSparseRecorded
	loadMigrationLiveJSON(t, "sparse_token_selectors.json", &recorded)
	files, err := differential.Load(differentialDir)
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"listing", "vault"} {
		name := name
		t.Run(name, func(t *testing.T) {
			pair := queryPairs()[name]
			matching, nonmatching, token := migrationSparseMetadata(t, pair, files[name])
			db, seedTime := migrationSparseCompiledStore(t, pair, matching, nonmatching, recorded.Records, recorded.MatchingRecords)
			want := recorded.Compiled.Listing
			if name == "vault" {
				want = recorded.Compiled.Vault
			}
			lower, lowerTime := migrationSparseCompiledAnswer(t, pair, db, token)
			upper, upperTime := migrationSparseCompiledAnswer(t, pair, db, strings.ToUpper(token))
			lower.ID, upper.ID = want.ID, want.ID
			if lower != want || upper != want {
				t.Fatalf("lower=%+v upper=%+v recorded=%+v", lower, upper, want)
			}
			t.Logf("records=%d matches=%d seed=%s lower_query=%s upper_query=%s", recorded.Records, recorded.MatchingRecords, seedTime, lowerTime, upperTime)
		})
	}
}
