package main

import (
	"flag"
	"testing"

	"github.com/stretchr/testify/require"
)

var submitTIgnorePending = flag.Bool("submit-t-ignore-pending", false, "require submit completion cases to satisfy every rule")

type submitTPendingEntry struct {
	owner string
	rules []string
}

// Entries are removed as the owning change satisfies the corresponding rules.
var submitTPending = map[faultPair]submitTPendingEntry{
	{"ET-1", "write-cuts"}:                                    {"E-1a", []string{"ER1", "ER3"}},
	{"ET-2", "once"}:                                          {"E-1a", []string{"ER1", "ER3"}},
	{"ET-2", "persistent"}:                                    {"E-1a", []string{"ER3"}},
	{"ET-3", "deleted-output"}:                                {"E-1a", []string{"ER2"}},
	{"ET-4", "canonical+canonical"}:                           {"E-1a", []string{"ER6"}},
	{"ET-4", "canonical+legacy"}:                              {"E-1a", []string{"ER6"}},
	{"ET-4", "canonical+recorded-gasp"}:                       {"E-1a", []string{"ER6"}},
	{"ET-4", "canonical+gasp-fallback"}:                       {"E-1a", []string{"ER6"}},
	{"ET-4", "canonical+advertisement"}:                       {"E-1a", []string{"ER6"}},
	{"ET-4", "canonical+explicit-advertisement"}:              {"E-1a", []string{"ER6"}},
	{"ET-4", "legacy+legacy"}:                                 {"E-1a", []string{"ER6"}},
	{"ET-4", "legacy+recorded-gasp"}:                          {"E-1a", []string{"ER6"}},
	{"ET-4", "legacy+gasp-fallback"}:                          {"E-1a", []string{"ER6"}},
	{"ET-4", "legacy+advertisement"}:                          {"E-1a", []string{"ER6"}},
	{"ET-4", "legacy+explicit-advertisement"}:                 {"E-1a", []string{"ER6"}},
	{"ET-4", "recorded-gasp+recorded-gasp"}:                   {"E-1a", []string{"ER6"}},
	{"ET-4", "recorded-gasp+gasp-fallback"}:                   {"E-1a", []string{"ER6"}},
	{"ET-4", "recorded-gasp+advertisement"}:                   {"E-1a", []string{"ER6"}},
	{"ET-4", "recorded-gasp+explicit-advertisement"}:          {"E-1a", []string{"ER6"}},
	{"ET-4", "gasp-fallback+gasp-fallback"}:                   {"E-1a", []string{"ER6"}},
	{"ET-4", "gasp-fallback+advertisement"}:                   {"E-1a", []string{"ER6"}},
	{"ET-4", "gasp-fallback+explicit-advertisement"}:          {"E-1a", []string{"ER6"}},
	{"ET-4", "advertisement+advertisement"}:                   {"E-1a", []string{"ER6"}},
	{"ET-4", "advertisement+explicit-advertisement"}:          {"E-1a", []string{"ER6"}},
	{"ET-4", "explicit-advertisement+explicit-advertisement"}: {"E-1a", []string{"ER6"}},
	{"ET-5", "overlapping-topics"}:                            {"E-1a", []string{"ER6"}},
	{"ET-5", "repeated-topic"}:                                {"E-1a", []string{"ER6"}},
	{"ET-16", "completion-write-fault"}:                       {"E-1a", []string{"ER3"}},
	{"ET-16", "double-completion"}:                            {"E-1a", []string{"ER3"}},
	{"ET-4", "wrapped-gasp-fallback"}:                         {"E-1a", []string{"ER6"}},
	{"ET-4", "wrapped-advertisement-revocation"}:              {"E-1a", []string{"ER6"}},
	{"ET-7", "unreadable-beef"}:                               {"E-1a", []string{"ER4"}},
	{"ET-7", "bad-declared-event"}:                            {"E-1a", []string{"ER4"}},
	{"ET-9", "partial"}:                                       {"E-1a", []string{"ER1", "ER9"}},
	{"ET-9", "migrated-nil-spender"}:                          {"E-1a", []string{"ER1", "ER9"}},
	{"ET-9", "rollback"}:                                      {"E-1a", []string{"ER1", "ER9"}},
	{"ET-13", "race"}:                                         {"E-1a", []string{"ER8"}},
	{"ET-13", "skip-deleted"}:                                 {"E-1a", []string{"ER8"}},
	{"ET-13", "abandon"}:                                      {"E-1a", []string{"ER8"}},
	{"ET-15", "spend-during-resume"}:                          {"E-1a", []string{"ER5"}},
	{"ET-17", "publication-off"}:                              {"E-1a", []string{"ER4"}},
	{"ET-17", "closed"}:                                       {"E-1a", []string{"ER4"}},
	{"ET-18", "concurrent-replay"}:                            {"E-1a", []string{"ER6"}},
	{"ET-11", "ls_identity"}:                                  {"E-1b", []string{"ER5"}},
	{"ET-11", "ls_users"}:                                     {"E-1b", []string{"ER5"}},
	{"ET-11", "ls_kvstore"}:                                   {"E-1b", []string{"ER5"}},
	{"ET-11", "ls_uhrp"}:                                      {"E-1b", []string{"ER5"}},
	{"ET-11", "ls_messagebox"}:                                {"E-1b", []string{"ER5"}},
	{"ET-11", "ls_ship"}:                                      {"E-1b", []string{"ER5"}},
	{"ET-11", "ls_slap"}:                                      {"E-1b", []string{"ER5"}},
	{"ET-11", "ship-spend-notice"}:                            {"E-1b", []string{"ER5"}},
}

// The baseline is fixed when the tests land. Pending subjects can only be removed.
var submitTPendingBaseline = map[faultPair]submitTPendingEntry{
	{"ET-1", "write-cuts"}:                                    {"E-1a", []string{"ER1", "ER3"}},
	{"ET-2", "once"}:                                          {"E-1a", []string{"ER1", "ER3"}},
	{"ET-2", "persistent"}:                                    {"E-1a", []string{"ER3"}},
	{"ET-3", "deleted-output"}:                                {"E-1a", []string{"ER2"}},
	{"ET-4", "canonical+canonical"}:                           {"E-1a", []string{"ER6"}},
	{"ET-4", "canonical+legacy"}:                              {"E-1a", []string{"ER6"}},
	{"ET-4", "canonical+recorded-gasp"}:                       {"E-1a", []string{"ER6"}},
	{"ET-4", "canonical+gasp-fallback"}:                       {"E-1a", []string{"ER6"}},
	{"ET-4", "canonical+advertisement"}:                       {"E-1a", []string{"ER6"}},
	{"ET-4", "canonical+explicit-advertisement"}:              {"E-1a", []string{"ER6"}},
	{"ET-4", "legacy+legacy"}:                                 {"E-1a", []string{"ER6"}},
	{"ET-4", "legacy+recorded-gasp"}:                          {"E-1a", []string{"ER6"}},
	{"ET-4", "legacy+gasp-fallback"}:                          {"E-1a", []string{"ER6"}},
	{"ET-4", "legacy+advertisement"}:                          {"E-1a", []string{"ER6"}},
	{"ET-4", "legacy+explicit-advertisement"}:                 {"E-1a", []string{"ER6"}},
	{"ET-4", "recorded-gasp+recorded-gasp"}:                   {"E-1a", []string{"ER6"}},
	{"ET-4", "recorded-gasp+gasp-fallback"}:                   {"E-1a", []string{"ER6"}},
	{"ET-4", "recorded-gasp+advertisement"}:                   {"E-1a", []string{"ER6"}},
	{"ET-4", "recorded-gasp+explicit-advertisement"}:          {"E-1a", []string{"ER6"}},
	{"ET-4", "gasp-fallback+gasp-fallback"}:                   {"E-1a", []string{"ER6"}},
	{"ET-4", "gasp-fallback+advertisement"}:                   {"E-1a", []string{"ER6"}},
	{"ET-4", "gasp-fallback+explicit-advertisement"}:          {"E-1a", []string{"ER6"}},
	{"ET-4", "advertisement+advertisement"}:                   {"E-1a", []string{"ER6"}},
	{"ET-4", "advertisement+explicit-advertisement"}:          {"E-1a", []string{"ER6"}},
	{"ET-4", "explicit-advertisement+explicit-advertisement"}: {"E-1a", []string{"ER6"}},
	{"ET-5", "overlapping-topics"}:                            {"E-1a", []string{"ER6"}},
	{"ET-5", "repeated-topic"}:                                {"E-1a", []string{"ER6"}},
	{"ET-16", "completion-write-fault"}:                       {"E-1a", []string{"ER3"}},
	{"ET-16", "double-completion"}:                            {"E-1a", []string{"ER3"}},
	{"ET-4", "wrapped-gasp-fallback"}:                         {"E-1a", []string{"ER6"}},
	{"ET-4", "wrapped-advertisement-revocation"}:              {"E-1a", []string{"ER6"}},
	{"ET-7", "unreadable-beef"}:                               {"E-1a", []string{"ER4"}},
	{"ET-7", "bad-declared-event"}:                            {"E-1a", []string{"ER4"}},
	{"ET-9", "partial"}:                                       {"E-1a", []string{"ER1", "ER9"}},
	{"ET-9", "migrated-nil-spender"}:                          {"E-1a", []string{"ER1", "ER9"}},
	{"ET-9", "rollback"}:                                      {"E-1a", []string{"ER1", "ER9"}},
	{"ET-13", "race"}:                                         {"E-1a", []string{"ER8"}},
	{"ET-13", "skip-deleted"}:                                 {"E-1a", []string{"ER8"}},
	{"ET-13", "abandon"}:                                      {"E-1a", []string{"ER8"}},
	{"ET-15", "spend-during-resume"}:                          {"E-1a", []string{"ER5"}},
	{"ET-17", "publication-off"}:                              {"E-1a", []string{"ER4"}},
	{"ET-17", "closed"}:                                       {"E-1a", []string{"ER4"}},
	{"ET-18", "concurrent-replay"}:                            {"E-1a", []string{"ER6"}},
	{"ET-11", "ls_identity"}:                                  {"E-1b", []string{"ER5"}},
	{"ET-11", "ls_users"}:                                     {"E-1b", []string{"ER5"}},
	{"ET-11", "ls_kvstore"}:                                   {"E-1b", []string{"ER5"}},
	{"ET-11", "ls_uhrp"}:                                      {"E-1b", []string{"ER5"}},
	{"ET-11", "ls_messagebox"}:                                {"E-1b", []string{"ER5"}},
	{"ET-11", "ls_ship"}:                                      {"E-1b", []string{"ER5"}},
	{"ET-11", "ls_slap"}:                                      {"E-1b", []string{"ER5"}},
	{"ET-11", "ship-spend-notice"}:                            {"E-1b", []string{"ER5"}},
}

func TestSubmitT(t *testing.T) {
	submitTLoopbackOnly(t)
	pending := make(map[faultPair]faultExpectation)
	for pair, entry := range submitTPending {
		require.Equal(t, submitTPendingBaseline[pair], entry, "%s/%s added or changed in the pending map", pair.caseID, pair.subject)
		if !*submitTIgnorePending {
			pending[pair] = faultExpectation{reason: entry.owner, rules: entry.rules}
		}
	}
	suite := newFaultSuite(t, pending)
	suite.run("ET-1", []string{"write-cuts"}, []string{"ER1", "ER3"}, submitTWriteCuts)
	suite.run("ET-2", []string{"once", "persistent"}, []string{"ER1", "ER3", "ER4"}, submitTCallback)
	suite.run("ET-3", []string{"deleted-output"}, []string{"ER2"}, submitTNoResurrection)
	suite.run("ET-4", append(submitTPathPairs(), "wrapped-gasp-fallback", "wrapped-advertisement-revocation"), []string{"ER6"}, func(t *testing.T, subject string) error {
		tracker := submitTEmptyTracker(t)
		if subject == "wrapped-gasp-fallback" {
			return submitTWrappedFallback(t, tracker)
		}
		return submitTPathRace(t, subject, tracker)
	})
	suite.run("ET-5", []string{"overlapping-topics", "repeated-topic"}, []string{"ER6"}, submitTOverlap)
	suite.run("ET-6", []string{"legacy-ack"}, []string{"ER7"}, submitTLegacyAck)
	suite.run("ET-16", []string{"admission-write-fault", "completion-write-fault", "double-completion"}, []string{"ER3"}, submitTClaimFault)
	submitTRunOwned(suite, "ET-7", "E-1a", []string{"unreadable-beef", "bad-declared-event"}, []string{"ER4", "ER3"}, submitTTerminal)
	submitTRunOwned(suite, "ET-9", "E-1a", []string{"complete", "partial", "migrated-nil-spender", "rollback"}, []string{"ER1", "ER9"}, submitTUpgrade)
	submitTRunOwned(suite, "ET-13", "E-1a", []string{"race", "skip-deleted", "abandon"}, []string{"ER8"}, submitTDeclaredResume)
	submitTRunOwned(suite, "ET-14", "E-1a", []string{"retained-spend"}, []string{"ER1"}, submitTRetain)
	submitTRunOwned(suite, "ET-15", "E-1a", []string{"spend-during-resume"}, []string{"ER2", "ER5"}, submitTSpendDuringResume)
	submitTRunOwned(suite, "ET-17", "E-1a", []string{"publication-off", "closed"}, []string{"ER4"}, submitTPeriodic)
	submitTRunOwned(suite, "ET-18", "E-1a", []string{"concurrent-replay"}, []string{"ER6", "ER4"}, submitTSingleFlight)
	submitTRunOwned(suite, "ET-11", "E-1b", append(append([]string(nil), submitTLookupSubjects...), "ship-spend-notice"), []string{"ER5"}, func(t *testing.T, subject string) error {
		if subject == "ship-spend-notice" {
			return submitTRepeatSpendNotice(t, subject)
		}
		return submitTRepeatCallbacks(t, subject)
	})
	submitTRunOwned(suite, "ET-12", "E-1b", submitTLookupSubjects, []string{"ER5"}, submitTMinimalSpend)
	submitTRunOwned(suite, "ET-19", "none", []string{"pure-removal", "sidecar-notice"}, nil, submitTFences)
	for pair := range submitTPendingBaseline {
		require.True(t, suite.registered[pair], "%s/%s removed from the suite", pair.caseID, pair.subject)
	}
}

func submitTRunOwned(suite *faultSuite, id, owner string, subjects, rules []string, run func(*testing.T, string) error) {
	suite.Helper()
	for _, subject := range subjects {
		if entry, pending := submitTPendingBaseline[faultPair{id, subject}]; pending {
			require.Equal(suite.T, owner, entry.owner, "%s/%s owner", id, subject)
		}
	}
	suite.run(id, subjects, rules, func(t *testing.T, subject string) error {
		t.Logf("owner %s", owner)
		return run(t, subject)
	})
}
