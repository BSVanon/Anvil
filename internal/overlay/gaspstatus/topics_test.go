package gaspstatus

import (
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strconv"
	"testing"

	"github.com/BSVanon/Anvil/internal/overlay/storage"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/syndtr/goleveldb/leveldb"
)

const initialSyncDoneHeader = "X-Overlay-Gasp-Initial-Sync-Done"

type lookupCompletionState struct {
	owed, generation int
}

type lookupCompletionFixture struct {
	states      map[string]lookupCompletionState
	evaluations []int
}

func (f *lookupCompletionFixture) add(topic string) {
	state := f.states[topic]
	state.owed++
	state.generation++
	f.states[topic] = state
}

func (f *lookupCompletionFixture) BeginCompletionClaim(topics ...string) func() bool {
	read := func() lookupCompletionState {
		var total lookupCompletionState
		for topic, state := range f.states {
			if len(topics) == 0 || slices.Contains(topics, topic) {
				total.owed += state.owed
				total.generation += state.generation
			}
		}
		return total
	}
	before := read()
	index := len(f.evaluations)
	f.evaluations = append(f.evaluations, 0)
	return func() bool {
		f.evaluations[index]++
		return before.owed == 0 && before == read()
	}
}

func TestLookupReadinessCompletionScope(t *testing.T) {
	for _, tc := range []struct {
		name, service, owed, added string
		unsynced                   bool
		initial, topic             string
	}{
		{name: "other topic owed", service: "b", owed: "A", initial: "true", topic: "true"},
		{name: "answer topic owed", service: "a", owed: "A", initial: "false", topic: "false"},
		{name: "before selection", owed: "A", initial: "false"},
		{name: "unknown binding", service: "unbound", owed: "A", initial: "false"},
		{name: "answer topic changes", service: "b", added: "B", initial: "false", topic: "false"},
		{name: "other topic changes", service: "b", added: "A", initial: "true", topic: "true"},
		{name: "GASP still unsynced", service: "b", unsynced: true, initial: "false", topic: "true"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tracker := New(60)
			tracker.MarkEnabled()
			tracker.RecordTopicSuccess("A")
			tracker.RecordTopicSuccess("B")
			if !tc.unsynced {
				tracker.RecordSuccess()
			}
			readiness := &LookupReadiness{Tracker: tracker, ServiceTopics: map[string][]string{
				"a": {"A"}, "b": {"B"},
			}}
			// Start with the headers an otherwise current answer would emit.
			topicSync := readiness.HeaderValue(tc.service)
			completion := &lookupCompletionFixture{states: make(map[string]lookupCompletionState)}
			if tc.owed != "" {
				completion.add(tc.owed)
			}
			readiness.Completion = completion
			rec := httptest.NewRecorder()
			claim := readiness.BracketLookup(rec)
			claim.Header().Set(initialSyncDoneHeader, strconv.FormatBool(tracker.Snapshot().InitialSyncDone))
			if tc.service != "" {
				claim.Select(tc.service)
			}
			if topicSync != "" {
				claim.Header().Set(TopicSyncDoneHeader, topicSync)
				claim.Header().Set("X-Overlay-Complete", "true")
			}
			if tc.added != "" {
				completion.add(tc.added)
			}
			claim.WriteHeader(http.StatusOK)
			header := rec.Result().Header
			assert.Equal(t, tc.initial, header.Get(initialSyncDoneHeader), initialSyncDoneHeader)
			assert.Equal(t, tc.topic, header.Get(TopicSyncDoneHeader), TopicSyncDoneHeader)
			assert.Equal(t, tc.topic, header.Get("X-Overlay-Complete"), "X-Overlay-Complete")
			for _, evaluations := range completion.evaluations {
				assert.LessOrEqual(t, evaluations, 1, "claim evaluated more than once")
			}
		})
	}
}

func TestLookupReadinessUnreadableCompletion(t *testing.T) {
	for _, tc := range []struct {
		name         string
		boot, closed bool
		failedTopics map[string]bool
		a, b         string
	}{
		{name: "counts not loaded", boot: true, a: "false", b: "false"},
		{name: "owed scan fails", closed: true, a: "false", b: "false"},
		{name: "replay failed for one topic", failedTopics: map[string]bool{"A": true}, a: "false", b: "true"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, err := leveldb.OpenFile(filepath.Join(t.TempDir(), "overlay"), nil)
			require.NoError(t, err)
			if tc.closed {
				require.NoError(t, db.Close()) // The owed scan fails before its first key.
			} else {
				t.Cleanup(func() { require.NoError(t, db.Close()) })
			}
			store := storage.NewForBoot(db)
			if !tc.boot {
				store = storage.New(db) // New loads the counts; on a closed DB the owed scan fails.
			}
			if tc.failedTopics != nil {
				store.LoadCompletionCounts(true, tc.failedTopics)
			}
			readiness := &LookupReadiness{
				ServiceTopics: map[string][]string{"a": {"A"}, "b": {"B"}},
				Completion:    store,
			}
			for service, want := range map[string]string{"a": tc.a, "b": tc.b} {
				rec := httptest.NewRecorder()
				claim := readiness.BracketLookup(rec)
				claim.Select(service)
				claim.Header().Set(initialSyncDoneHeader, "true")
				claim.WriteHeader(http.StatusOK)
				assert.Equal(t, want, rec.Result().Header.Get(initialSyncDoneHeader), service)
			}
		})
	}
}
