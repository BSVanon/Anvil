package main

import (
	"flag"
	"testing"

	"github.com/stretchr/testify/require"
)

var identityTIgnorePending = flag.Bool("identity-t-ignore-pending", false, "require identity record cases to satisfy every rule")

const identityTFutureRelease = "v3.12.0"

type identityTPendingPair struct {
	owner string
	rules []string
}

// Entries are removed as their owning changes satisfy the corresponding rules.
var identityTPending = map[faultPair]identityTPendingPair{
	{"RT-1", "index"}:                      {"3.0b", []string{"RR2"}},
	{"RT-2", "index"}:                      {"3.0c", []string{"RR4"}},
	{"RT-3", "index"}:                      {"3.0c", []string{"RR3", "RR6"}},
	{"RT-4", "index"}:                      {"3.0c", []string{"RR6"}},
	{"RT-4", "delete"}:                     {"3.0b", []string{"RR2"}},
	{"RT-5", "index"}:                      {"3.0c", []string{"RR3", "RR5"}},
	{"RT-6", "index"}:                      {"3.0c", []string{"RR5"}},
	{"RT-10", "index"}:                     {"3.2a", []string{"RR7"}},
	{"RT-11", "index"}:                     {"3.2b", []string{"RR1"}},
	{"RT-12", "admission"}:                 {"3.0a", []string{"RR8"}},
	{"RT-12", "index"}:                     {"3.0b", []string{"RR8"}},
	{"RT-12", "conversion"}:                {"3.0c", []string{"RR8"}},
	{"RT-13", "index"}:                     {"3.0c", []string{"RR2"}},
	{"RT-14", "index"}:                     {"3.0c", []string{"RR1", "RR3"}},
	{"RT-15", "serving"}:                   {"3.0c", []string{"RR3"}},
	{"RT-15", "requesting"}:                {"3.0c", []string{"RR3"}},
	{"RT-15", "round"}:                     {"3.1c", []string{"RR4"}},
	{"RT-16", "resolve-http"}:              {"3.1d", []string{"RR12"}},
	{"RT-16", "in-process"}:                {"3.1a", []string{"RR12"}},
	{"RT-17", "resolve-http"}:              {"3.1d", []string{"RR11"}},
	{"RT-17", "in-process"}:                {"3.1b", []string{"RR11"}},
	{"RT-18", "resolve-http"}:              {identityTFutureRelease, []string{"RR9"}},
	{"RT-18", identityTLaunchHTTP}:         {"3.1d", []string{"RR9"}},
	{"RT-18", identityTLaunchProcess}:      {"3.1c", []string{"RR9"}},
	{"RT-18", "in-process"}:                {identityTFutureRelease, []string{"RR9"}},
	{"RT-19", "resolve-http"}:              {identityTFutureRelease, []string{"RR9", "RR10"}},
	{"RT-19", identityTLaunchHTTP}:         {"3.1d", []string{"RR9", "RR10"}},
	{"RT-19", identityTLaunchProcess}:      {"3.1b", []string{"RR9", "RR10"}},
	{"RT-19", "in-process"}:                {identityTFutureRelease, []string{"RR9", "RR10"}},
	{"RT-19", "in-process-peer-authority"}: {identityTFutureRelease, []string{"RR9", "RR10"}},
	{"RT-20", "resolve-http"}:              {identityTFutureRelease, []string{"RR9"}},
	{"RT-20", identityTLaunchHTTP}:         {"3.1d", []string{"RR9"}},
	{"RT-20", identityTLaunchProcess}:      {"3.1c", []string{"RR9"}},
	{"RT-20", "in-process"}:                {identityTFutureRelease, []string{"RR9"}},
	{"RT-21", "resolve-http"}:              {identityTFutureRelease, []string{"RR10"}},
	{"RT-21", identityTLaunchHTTP}:         {"3.1d", []string{"RR10"}},
	{"RT-21", identityTLaunchProcess}:      {"3.1b", []string{"RR10"}},
	{"RT-21", "in-process"}:                {identityTFutureRelease, []string{"RR10"}},
	{"RT-21", "in-process-peer-authority"}: {identityTFutureRelease, []string{"RR10"}},
	{"RT-22", "resolve-http"}:              {identityTFutureRelease, []string{"RR10"}},
	{"RT-22", identityTLaunchHTTP}:         {"3.1d", []string{"RR10"}},
	{"RT-22", identityTLaunchProcess}:      {"3.1b", []string{"RR10"}},
	{"RT-22", "in-process"}:                {identityTFutureRelease, []string{"RR10"}},
	{"RT-22", "in-process-peer-authority"}: {identityTFutureRelease, []string{"RR10"}},
	{"RT-23", "resolve-http"}:              {identityTFutureRelease, []string{"RR9"}},
	{"RT-23", identityTLaunchHTTP}:         {"3.1d", []string{"RR9"}},
	{"RT-23", identityTLaunchProcess}:      {"3.1c", []string{"RR9"}},
	{"RT-23", "in-process"}:                {identityTFutureRelease, []string{"RR9"}},
	{"RT-24", "resolve-http"}:              {identityTFutureRelease, []string{"RR12"}},
	{"RT-24", identityTLaunchHTTP}:         {"3.1d", []string{"RR12"}},
	{"RT-24", identityTLaunchProcess}:      {"3.1b", []string{"RR12"}},
	{"RT-24", "in-process"}:                {identityTFutureRelease, []string{"RR12"}},
	{"RT-24", "in-process-peer-authority"}: {identityTFutureRelease, []string{"RR12"}},
	{"RT-24", "peer-lookup"}:               {identityTFutureRelease, []string{"RR12"}},
	{"RT-25", "resolve-http"}:              {identityTFutureRelease, []string{"RR6", "RR9"}},
	{"RT-25", identityTLaunchHTTP}:         {"3.1d", []string{"RR6", "RR9"}},
	{"RT-25", identityTLaunchProcess}:      {"3.1b", []string{"RR6", "RR9"}},
	{"RT-25", "in-process"}:                {identityTFutureRelease, []string{"RR6", "RR9"}},
	{"RT-26", "resolve-http"}:              {identityTFutureRelease, []string{"RR9"}},
	{"RT-26", identityTLaunchHTTP}:         {"3.1d", []string{"RR9"}},
	{"RT-26", identityTLaunchProcess}:      {"3.1c", []string{"RR9"}},
	{"RT-26", "in-process"}:                {identityTFutureRelease, []string{"RR9"}},
	{"RT-27", "resolve-http"}:              {identityTFutureRelease, []string{"RR9"}},
	{"RT-27", identityTLaunchHTTP}:         {"3.1d", []string{"RR9"}},
	{"RT-27", identityTLaunchProcess}:      {"3.1c", []string{"RR9"}},
	{"RT-28", "resolve-http"}:              {identityTFutureRelease, []string{"RR12", "RR14"}},
	{"RT-28", identityTLaunchHTTP}:         {"3.1d", []string{"RR12", "RR14"}},
	{"RT-28", identityTLaunchProcess}:      {"3.1c", []string{"RR12", "RR14"}},
	{"RT-29", "resolve-http"}:              {identityTFutureRelease, []string{"RR9"}},
	{"RT-29", identityTLaunchHTTP}:         {"3.1d", []string{"RR9"}},
	{"RT-29", identityTLaunchProcess}:      {"3.1c", []string{"RR9"}},
	{"RT-29", "in-process"}:                {identityTFutureRelease, []string{"RR9"}},
	{"RT-HTTP-Control", "resolve-http"}:    {"3.1d", []string{"RR1"}},
}

// A pending owner change updates the baseline explicitly. The launch-mode
// decision moved the negative and exact-peer subjects below to v3.12.0 and
// added both launch subjects without changing the earlier rules.
var identityTPendingBaseline = map[faultPair]string{
	{"RT-1", "index"}:                   "3.0b",
	{"RT-2", "index"}:                   "3.0c",
	{"RT-3", "index"}:                   "3.0c",
	{"RT-4", "index"}:                   "3.0c",
	{"RT-4", "delete"}:                  "3.0b",
	{"RT-5", "index"}:                   "3.0c",
	{"RT-6", "index"}:                   "3.0c",
	{"RT-10", "index"}:                  "3.2a",
	{"RT-11", "index"}:                  "3.2b",
	{"RT-12", "admission"}:              "3.0a",
	{"RT-12", "index"}:                  "3.0b",
	{"RT-12", "conversion"}:             "3.0c",
	{"RT-13", "index"}:                  "3.0c",
	{"RT-14", "index"}:                  "3.0c",
	{"RT-15", "serving"}:                "3.0c",
	{"RT-15", "requesting"}:             "3.0c",
	{"RT-15", "round"}:                  "3.1c",
	{"RT-16", "resolve-http"}:           "3.1d",
	{"RT-16", "in-process"}:             "3.1a",
	{"RT-17", "resolve-http"}:           "3.1d",
	{"RT-17", "in-process"}:             "3.1b",
	{"RT-HTTP-Control", "resolve-http"}: "3.1d",

	// Existing subjects reassigned by the launch-mode decision.
	{"RT-18", "resolve-http"}:              identityTFutureRelease,
	{"RT-18", "in-process"}:                identityTFutureRelease,
	{"RT-19", "resolve-http"}:              identityTFutureRelease,
	{"RT-19", "in-process"}:                identityTFutureRelease,
	{"RT-19", "in-process-peer-authority"}: identityTFutureRelease,
	{"RT-20", "resolve-http"}:              identityTFutureRelease,
	{"RT-20", "in-process"}:                identityTFutureRelease,
	{"RT-21", "resolve-http"}:              identityTFutureRelease,
	{"RT-21", "in-process"}:                identityTFutureRelease,
	{"RT-21", "in-process-peer-authority"}: identityTFutureRelease,
	{"RT-22", "resolve-http"}:              identityTFutureRelease,
	{"RT-22", "in-process"}:                identityTFutureRelease,
	{"RT-22", "in-process-peer-authority"}: identityTFutureRelease,
	{"RT-23", "resolve-http"}:              identityTFutureRelease,
	{"RT-23", "in-process"}:                identityTFutureRelease,
	{"RT-24", "resolve-http"}:              identityTFutureRelease,
	{"RT-24", "in-process"}:                identityTFutureRelease,
	{"RT-24", "in-process-peer-authority"}: identityTFutureRelease,
	{"RT-24", "peer-lookup"}:               identityTFutureRelease,
	{"RT-25", "resolve-http"}:              identityTFutureRelease,
	{"RT-25", "in-process"}:                identityTFutureRelease,
	{"RT-26", "resolve-http"}:              identityTFutureRelease,
	{"RT-26", "in-process"}:                identityTFutureRelease,
	{"RT-27", "resolve-http"}:              identityTFutureRelease,
	{"RT-28", "resolve-http"}:              identityTFutureRelease,
	{"RT-29", "resolve-http"}:              identityTFutureRelease,
	{"RT-29", "in-process"}:                identityTFutureRelease,

	// Added by the launch-mode decision.
	{"RT-18", identityTLaunchHTTP}:    "3.1d",
	{"RT-18", identityTLaunchProcess}: "3.1c",
	{"RT-19", identityTLaunchHTTP}:    "3.1d",
	{"RT-19", identityTLaunchProcess}: "3.1b",
	{"RT-20", identityTLaunchHTTP}:    "3.1d",
	{"RT-20", identityTLaunchProcess}: "3.1c",
	{"RT-21", identityTLaunchHTTP}:    "3.1d",
	{"RT-21", identityTLaunchProcess}: "3.1b",
	{"RT-22", identityTLaunchHTTP}:    "3.1d",
	{"RT-22", identityTLaunchProcess}: "3.1b",
	{"RT-23", identityTLaunchHTTP}:    "3.1d",
	{"RT-23", identityTLaunchProcess}: "3.1c",
	{"RT-24", identityTLaunchHTTP}:    "3.1d",
	{"RT-24", identityTLaunchProcess}: "3.1b",
	{"RT-25", identityTLaunchHTTP}:    "3.1d",
	{"RT-25", identityTLaunchProcess}: "3.1b",
	{"RT-26", identityTLaunchHTTP}:    "3.1d",
	{"RT-26", identityTLaunchProcess}: "3.1c",
	{"RT-27", identityTLaunchHTTP}:    "3.1d",
	{"RT-27", identityTLaunchProcess}: "3.1c",
	{"RT-28", identityTLaunchHTTP}:    "3.1d",
	{"RT-28", identityTLaunchProcess}: "3.1c",
	{"RT-29", identityTLaunchHTTP}:    "3.1d",
	{"RT-29", identityTLaunchProcess}: "3.1c",
}

func identityTPendingOwnerRegistered(pair faultPair, owner string) bool {
	switch pair.subject {
	case identityTLaunchProcess:
		return identityTLaunchInProcessResolve[pair.caseID] != nil
	case "resolve-http", identityTLaunchHTTP:
		return owner == "3.1d" && identityT3_1dRoute != nil
	case "in-process":
		switch owner {
		case "3.1a":
			return identityT3_1aAnchor != nil
		case "3.1b":
			return identityTInProcessResolve[pair.caseID] != nil
		}
	}
	return false
}

func TestIdentityTPendingHistory(t *testing.T) {
	for pair, entry := range identityTPending {
		owner, exists := identityTPendingBaseline[pair]
		require.True(t, exists, "pending pair %s/%s is absent from the baseline", pair.caseID, pair.subject)
		require.Equal(t, owner, entry.owner, "pending pair %s/%s changed owner", pair.caseID, pair.subject)
		require.False(t, identityTPendingOwnerRegistered(pair, entry.owner),
			"pending pair %s/%s remains listed after owner %s registered", pair.caseID, pair.subject, entry.owner)
	}
}

func identityTFaultExpectation(pair faultPair, entry identityTPendingPair) faultExpectation {
	// RT-25 already exercises the fault and recovery through the shared
	// launch route. Its legacy HTTP pair stays pending until v3.12.0.
	allowPass := pair == (faultPair{"RT-25", "resolve-http"}) && entry.owner == identityTFutureRelease &&
		identityT3_1dRoute != nil && identityTWriteExactPeer == nil
	return faultExpectation{reason: entry.owner, rules: entry.rules, allowPass: allowPass}
}

func TestIdentityT(t *testing.T) {
	var pending map[faultPair]faultExpectation
	if !*identityTIgnorePending {
		pending = make(map[faultPair]faultExpectation, len(identityTPending))
		for pair, entry := range identityTPending {
			pending[pair] = identityTFaultExpectation(pair, entry)
		}
	}
	s := newFaultSuite(t, pending)
	subject := []string{"index"}
	s.run("RT-1", subject, []string{"RR2"}, identityTLateAdmission)
	s.run("RT-2", subject, []string{"RR4"}, identityTDirty)
	s.run("RT-3", subject, []string{"RR3", "RR6"}, identityTUnreadablePrimary)
	s.run("RT-4", []string{"index", "delete"}, []string{"RR6", "RR2"}, func(t *testing.T, subject string) error {
		if subject == "delete" {
			return identityTCorruptBeforeDelete(t, subject)
		}
		return identityTUnreadableItem(t, subject)
	})
	s.run("RT-5", subject, []string{"RR3", "RR5"}, identityTProcessStops)
	s.run("RT-6", subject, []string{"RR5"}, identityTFullDisk)
	s.run("RT-7", subject, []string{"RR5"}, identityTTransientRead)
	s.run("RT-9", subject, []string{"RR7"}, identityTTies)
	s.run("RT-10", subject, []string{"RR7"}, identityTPages)
	s.run("RT-11", subject, []string{"RR1"}, identityTFiltered)
	s.run("RT-12", []string{"admission", "index", "conversion"}, []string{"RR8"}, identityTDuplicates)
	s.run("RT-13", subject, []string{"RR13", "RR2"}, identityTStaleLegacy)
	s.run("RT-14", subject, []string{"RR1", "RR3"}, identityTThreeSurfaces)
	s.run("RT-15", []string{"serving", "requesting", "round"}, []string{"RR3", "RR4"}, identityTGASP)
	identityTRunResolveCases(s)
	for pair := range identityTPendingBaseline {
		require.True(t, s.registered[pair], "baseline pair %s/%s was dropped from the suite", pair.caseID, pair.subject)
	}
}
