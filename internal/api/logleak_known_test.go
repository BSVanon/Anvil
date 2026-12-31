package api

import (
	"testing"

	"github.com/BSVanon/Anvil/internal/testlog"
)

func knownLogLeak(kind, detail, owner string) testlog.Known {
	return testlog.Known{Finding: testlog.Finding{Surface: "log", Kind: kind}, Detail: detail, Owner: owner}
}

var logLeakKnown = map[string][]testlog.Known{
	"GT-15": {{Finding: testlog.Finding{Surface: "body", Kind: "upstream"}, Detail: "planted opted-in public detail", Owner: "1.1"}},
}

func TestLogLeakKnownOwners(t *testing.T) {
	testlog.RequireKnownOwners(t, logLeakKnown)
}
