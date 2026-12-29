package api

import (
	"bytes"
	"crypto/sha256"
	_ "embed"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BSVanon/Anvil/internal/doctor"
	"github.com/BSVanon/Anvil/internal/headers"
	"github.com/BSVanon/Anvil/internal/overlay/declared"
	"github.com/BSVanon/Anvil/internal/overlay/declared/admission"
	declaredlookup "github.com/BSVanon/Anvil/internal/overlay/declared/lookup"
	"github.com/BSVanon/Anvil/internal/overlay/declared/operations"
	"github.com/BSVanon/Anvil/internal/overlay/health"
	"github.com/BSVanon/Anvil/internal/overlay/storage"
	"github.com/BSVanon/Anvil/internal/overlay/v3engine"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/stretchr/testify/require"
	"github.com/syndtr/goleveldb/leveldb"
)

// These are byte-for-byte LevelDB rows exported from bcc8cfb3 after inserting
// the holder output and calling the offline reindex path. In the gap fixture
// BEEF was deleted for the old rebuild (one skip) and restored before export.
//
//go:embed testdata/declared_holder_3103_healthy.json
var holder3103Healthy []byte

//go:embed testdata/declared_holder_3103_gap.json
var holder3103Gap []byte

const bootHolderTxID = "1c8dfae68679f5dd014bcf75493d62cc131b50840253bdc97ad08dd6c5bd741a"
const bootHolderOwner = "0279be667ef9dcbbac55a06295ce870b07029bfcdb2dce28d959f2815b16f81798"

func holder3103Rows(t *testing.T, raw []byte) map[string][]byte {
	t.Helper()
	rows := make(map[string][]byte)
	require.NoError(t, json.Unmarshal(raw, &rows))
	return rows
}

func TestCompleteDeclaredBootUpgrade(t *testing.T) {
	for _, tc := range []struct {
		name  string
		raw   []byte
		fault string
	}{
		{name: "healthy", raw: holder3103Healthy},
		{name: "retained_spent", raw: holder3103Healthy, fault: "retained_spent"},
		{name: "gap_with_restored_beef", raw: holder3103Gap},
		{name: "gap", raw: holder3103Gap, fault: "missing_beef"},
		{name: "unreadable_beef", raw: holder3103Gap, fault: "bad_beef"},
		{name: "mismatched_output", raw: holder3103Gap, fault: "mismatch"},
		{name: "no_marker", raw: holder3103Healthy, fault: "no_marker"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			dbPath := filepath.Join(dir, "overlay")
			topicsDir := filepath.Join(dir, "topics")
			require.NoError(t, os.Mkdir(topicsDir, 0700))
			require.NoError(t, os.WriteFile(filepath.Join(topicsDir, holderTopic+".json"), holderDeclaration, 0600))
			head, err := headers.NewTestStore(filepath.Join(dir, "headers"))
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, head.Close()) })
			rows := holder3103Rows(t, tc.raw)
			namespace := v3engine.DeclaredNamespace(holderTopic, fmt.Sprintf("%x", sha256.Sum256(holderDeclaration)))
			marker := declaredlookup.CompletionMarkerKey(namespace)
			require.Equal(t, []byte{1}, rows[string(marker)])
			beefKey := "beef3:" + bootHolderTxID
			outputKey := "ovl3:" + holderTopic + ":" + bootHolderTxID + ":0"
			uncovered := tc.fault == "missing_beef" || tc.fault == "bad_beef" || tc.fault == "mismatch"
			db, err := leveldb.OpenFile(dbPath, nil)
			require.NoError(t, err)
			for key, value := range rows {
				require.NoError(t, db.Put([]byte(key), value, nil))
			}
			switch tc.fault {
			case "retained_spent":
				beef, err := transaction.NewBeefFromBytes(rows[beefKey])
				require.NoError(t, err)
				tx := beef.FindTransaction(bootHolderTxID)
				require.NotNil(t, tx)
				outpoint := &transaction.Outpoint{Txid: *tx.TxID()}
				require.NoError(t, storage.New(db).MarkUTXOsAsSpent(t.Context(), []*transaction.Outpoint{outpoint}, holderTopic, tx.TxID()))
			case "missing_beef":
				require.NoError(t, db.Delete([]byte(beefKey), nil))
			case "bad_beef":
				require.NoError(t, db.Put([]byte(beefKey), []byte("invalid BEEF"), nil))
			case "mismatch":
				bad := bytes.Replace(rows[outputKey], []byte(`"index":0`), []byte(`"index":1`), 1)
				require.NotEqual(t, rows[outputKey], bad)
				require.NoError(t, db.Put([]byte(outputKey), bad, nil))
			case "no_marker":
				require.NoError(t, db.Delete(marker, nil))
			}
			require.NoError(t, db.Close())

			boot := func(complete, total string, expected []string) {
				t.Helper()
				db, err := leveldb.OpenFile(dbPath, nil)
				require.NoError(t, err)
				defer func() { require.NoError(t, db.Close()) }()
				var warnings bytes.Buffer
				logger := slog.New(slog.NewTextHandler(&warnings, nil))
				registry := health.New()
				eng, err := v3engine.New(&v3engine.Config{
					Storage: storage.New(db), LookupDB: db, HeadersStore: head, DeclaredDir: topicsDir,
					BuiltinTopics: []string{}, Logger: logger,
					OnDeclaredLoad: func(_ []declared.Loaded, _ []declared.Refused, _ map[string]*declaredlookup.LookupService, rebuild map[string]bool) {
						if rebuild[holderTopic] {
							registry.SuggestDeclaredReindex(holderTopic)
						}
					},
				})
				require.NoError(t, err)
				srv, _ := declaredCompleteRoutes(t, eng, holderTopic, holderService)
				query := legacyLookupQuestion(holderService, fmt.Sprintf(`{"tag":"%s","owner_key":%q}`, strings.Repeat("42", 32), bootHolderOwner))
				f := declaredCompleteFixture{srv: srv}
				f.check(t, query, complete, total, func(wire string, body []byte) {
					ids := declaredAnswerIDs(t, wire, body)
					require.Len(t, ids, len(expected))
					if len(expected) != 0 {
						require.Equal(t, expected, ids)
					}
				})
				admin := NewServer(ServerConfig{Admin: AdminConfig{
					TopicBoot:   operations.State{Loaded: []operations.Entry{{Manager: holderTopic}}},
					TopicHealth: registry,
				}})
				results := admin.adminDoctorDeclaredReindexResults()
				require.Len(t, results, 1)
				if complete == "false" {
					require.Equal(t, doctor.StatusWarn, results[0].Status)
					require.Equal(t, doctor.Code("declared_reindex_required"), results[0].Code)
					require.Contains(t, warnings.String(), "code=declared_rebuild_incomplete")
					require.NotContains(t, warnings.String(), bootHolderTxID)
				} else {
					require.Equal(t, doctor.StatusOK, results[0].Status)
				}
			}
			if uncovered {
				boot("false", "0", nil)
				boot("false", "0", nil)
				db, err := leveldb.OpenFile(dbPath, nil)
				require.NoError(t, err)
				require.NoError(t, db.Put([]byte(beefKey), rows[beefKey], nil))
				require.NoError(t, db.Put([]byte(outputKey), rows[outputKey], nil))
				require.NoError(t, db.Close())
			}
			boot("true", "1", []string{bootHolderTxID})
		})
	}
}

func TestCompleteDeclaredHolderCapturesByVersion(t *testing.T) {
	item, err := declared.Parse(holderDeclaration)
	require.NoError(t, err)
	manager := admission.NewTopicManager(item, slog.New(slog.NewTextHandler(io.Discard, nil)))
	rows := holder3103Rows(t, holder3103Healthy)
	beef, err := transaction.NewBeefFromBytes(rows["beef3:"+bootHolderTxID])
	require.NoError(t, err)
	tx := beef.FindTransaction(bootHolderTxID)
	require.NotNil(t, tx)
	captures, ok, err := manager.Extract(t.Context(), tx, 0)
	require.NoError(t, err)
	require.True(t, ok)
	var entries []declared.CapturedValue
	for capture := range captures.All() {
		entries = append(entries, capture)
	}
	encoded, err := json.Marshal(entries)
	require.NoError(t, err)
	db, err := leveldb.OpenFile(t.TempDir(), nil)
	require.NoError(t, err)
	defer func() { require.NoError(t, db.Close()) }()
	const namespace = "capture-version"
	svc, err := declaredlookup.New(item, db, manager, declaredlookup.Options{Namespace: namespace})
	require.NoError(t, err)
	require.NoError(t, svc.MarkComplete())
	version, err := db.Get(declaredlookup.CompletionMarkerKey(namespace), nil)
	require.NoError(t, err)
	require.Len(t, version, 1)
	expectedByVersion := map[byte]string{
		2: "921c734f0c89e4367f5458efa74b6751bf0807b85421023c33051befc81f7e35",
	}
	expected, ok := expectedByVersion[version[0]]
	require.True(t, ok, "pin the holder captures for the new coverage version")
	require.Equal(t, expected, fmt.Sprintf("%x", sha256.Sum256(encoded)), "holder capture changes require a coverage-version bump")
}
