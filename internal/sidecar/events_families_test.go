package sidecar

import (
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

var (
	oldFamilies = []string{"envelope.stored", "message.received", "watch.tx", "overlay.admitted",
		"payment.received", "chain.tip", "chain.reorg"}
	newFamilies = []string{"overlay.spent", "storage.stored", "storage.renewed", "storage.expired"}
)

// emitNew records one event of every new family, through the call each real
// source makes.
func emitNew(f controlFixture) {
	f.registry.RecordSpent("tm_topic", strings.Repeat("a", 64), 3, strings.Repeat("b", 64))
	f.journal.RecordStorageStored(strings.Repeat("c", 64), 1024, 1900000000)
	f.journal.RecordStorageRenewed(strings.Repeat("c", 64), 1024, 1900086400)
	f.journal.RecordStorageExpired(strings.Repeat("c", 64), 1024, 1900086400)
}

func readPage(t *testing.T, f controlFixture, query string, id uint64) eventPage {
	t.Helper()
	w := f.request(t, query, id)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	var page eventPage
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &page))
	return page
}

// The feed gains these four families after the seven it had, with exactly the
// fields the brief names and nothing else.
func TestNewFamiliesCarryOnlyTheirFields(t *testing.T) {
	require.Equal(t, oldFamilies, familyNames[:len(oldFamilies)], "the first seven families keep their names and order")
	require.Equal(t, append(slices.Clone(oldFamilies), newFamilies...), familyNames[:])
	f := eventControl(t, newFamilies...)
	emitNew(f)
	waitForSeq(t, f.journal, 4)
	page := readPage(t, f, "?limit=10", 1)
	want := []struct{ family, data string }{
		{"overlay.spent", `{"topic":"tm_topic","txid":"` + strings.Repeat("a", 64) + `","vout":3,"spending_txid":"` + strings.Repeat("b", 64) + `"}`},
		{"storage.stored", `{"hash":"` + strings.Repeat("c", 64) + `","size":1024,"expiry":1900000000}`},
		{"storage.renewed", `{"hash":"` + strings.Repeat("c", 64) + `","size":1024,"expiry":1900086400}`},
		{"storage.expired", `{"hash":"` + strings.Repeat("c", 64) + `","size":1024,"expiry":1900086400}`},
	}
	require.Len(t, page.Events, len(want))
	for i, event := range page.Events {
		require.Equal(t, want[i].family, event.Family)
		require.JSONEq(t, want[i].data, string(event.Data))
	}
}

// A family nobody is granted never reaches the journal, and asking for it is
// refused; the granted families around it are unchanged.
func TestUngrantedNewFamilyNeverAppears(t *testing.T) {
	for _, ungranted := range newFamilies {
		t.Run(ungranted, func(t *testing.T) {
			var granted []string
			for _, name := range append(slices.Clone(oldFamilies), newFamilies...) {
				if name != ungranted {
					granted = append(granted, name)
				}
			}
			f := eventControl(t, granted...)
			emitNew(f)
			f.journal.RecordTip(7, testHash("sentinel"))
			waitForSeq(t, f.journal, 4)
			page := readPage(t, f, "?limit=10", 1)
			require.Len(t, page.Events, 4, "three granted new events and the sentinel")
			var families []string
			for _, event := range page.Events {
				families = append(families, event.Family)
			}
			expected := []string{"chain.tip"}
			for _, name := range newFamilies {
				if name != ungranted {
					expected = append(expected, name)
				}
			}
			require.ElementsMatch(t, expected, families)
			w := f.request(t, "?families="+ungranted, 2)
			require.Equal(t, http.StatusForbidden, w.Code)
			require.Contains(t, w.Body.String(), "ERR_SIDECAR_SCOPE")
		})
	}
}

// With no new grant the new sources change nothing: no event, no sequence
// number, no worker, so the journal answers as it did before these families.
func TestNoNewGrantLeavesTheJournalUnchanged(t *testing.T) {
	f := eventControl(t, oldFamilies...)
	f.journal.RecordTip(1, testHash("one"))
	emitNew(f)
	f.journal.RecordTip(2, testHash("two"))
	waitForSeq(t, f.journal, 2)
	page := readPage(t, f, "?limit=10", 1)
	require.Equal(t, uint64(2), page.Next)
	require.Equal(t, uint64(0), page.Dropped)
	require.Len(t, page.Events, 2)
	require.JSONEq(t, `{"height":1,"hash":"one"}`, string(page.Events[0].Data))
	require.JSONEq(t, `{"height":2,"hash":"two"}`, string(page.Events[1].Data))
	for _, event := range page.Events {
		require.Equal(t, "chain.tip", event.Family)
	}

	idle := eventControl(t)
	emitNew(idle)
	require.True(t, journalIdle(idle.journal))
	var registry *Registry
	registry.RecordSpent("t", "x", 0, "y") // no registry, no journal: nothing happens
}

func TestNewFamiliesAndWatchScopeValidate(t *testing.T) {
	r := New(t.TempDir(), nil)
	entry := DefaultEntry("demo", "http://127.0.0.1:1")
	entry.Events = newFamilies
	entry.Scopes = []string{ScopeWatch}
	require.NoError(t, r.Add(entry))
	require.Equal(t, "watch", ScopeWatch)
	for _, bad := range []string{"storage.deleted", "overlay.spent ", "Storage.stored", "overlay.unspent"} {
		entry := DefaultEntry("bad", "http://127.0.0.1:1")
		entry.Events = []string{bad}
		require.Error(t, r.Add(entry), bad)
	}
	for _, scopes := range [][]string{{"Watch"}, {"watch", "watch"}, {"watching"}} {
		entry := DefaultEntry("bad", "http://127.0.0.1:1")
		entry.Scopes = scopes
		require.Error(t, r.Add(entry), scopes)
	}
}
