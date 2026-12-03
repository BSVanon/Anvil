package envelope

import (
	"bytes"
	"log/slog"
	"strings"
	"testing"

	"github.com/syndtr/goleveldb/leveldb"
)

// The durable index pass at boot counts and logs the stored records it cannot
// read, as the origin pass does, and boots anyway.
func TestDurableIndexPassCountsAndLogsUnreadableRecords(t *testing.T) {
	path := t.TempDir()
	s, err := NewStore(path, 3600, 65536)
	if err != nil {
		t.Fatal(err)
	}
	env := validDurableEnvelope(t)
	if err := s.Ingest(env); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}

	db, err := leveldb.OpenFile(path, nil)
	if err != nil {
		t.Fatal(err)
	}
	for key, value := range map[string]string{"d:legacy:bad-json": "{not json", "d:legacy:empty": ""} {
		if err := db.Put([]byte(key), []byte(value), nil); err != nil {
			_ = db.Close()
			t.Fatal(err)
		}
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })

	s, err = NewStore(path, 3600, 65536)
	if err != nil {
		t.Fatalf("unreadable stored records stopped the store from opening: %v", err)
	}
	defer s.Close()
	if got, err := s.QueryExactTopic(env.Topic, 10); err != nil || len(got) != 1 {
		t.Fatalf("readable envelope query = %d, %v", len(got), err)
	}
	var line string
	for _, l := range strings.Split(logs.String(), "\n") {
		if strings.Contains(l, "envelope index initialization skipped unreadable records") {
			line = l
		}
	}
	if line == "" || !strings.Contains(line, "skipped_records=2") {
		t.Fatalf("index pass did not log its 2 skipped records; logs:\n%s", logs.String())
	}
}
