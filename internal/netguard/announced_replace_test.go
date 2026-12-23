package netguard

import "testing"

// A source's announced set replaces its earlier one whole: an origin missing
// from the new, non-empty set is no longer Trusted.
func TestAnnouncedHostsAreReplacedNotMerged(t *testing.T) {
	ResetOperatorHostsForTest(t)
	SetOperatorHosts(nil)
	t.Cleanup(func() { SetAnnouncedHosts("gasp:t", nil) })
	const first, second = "https://192.168.1.20:8443", "https://192.168.1.21:8443"
	SetAnnouncedHosts("gasp:t", []string{first})
	if !OperatorTrusts(first) {
		t.Fatal("an announced origin is not Trusted")
	}
	SetAnnouncedHosts("gasp:t", []string{second})
	if OperatorTrusts(first) {
		t.Error("an origin missing from the new announced set is still Trusted")
	}
	if !OperatorTrusts(second) {
		t.Error("an origin in the new announced set is not Trusted")
	}
}

func TestRetainAnnouncedSourcesDropsTheOthersAtOnce(t *testing.T) {
	ResetOperatorHostsForTest(t)
	SetOperatorHosts(nil)
	t.Cleanup(func() { SetAnnouncedHosts("gasp:a", nil); SetAnnouncedHosts("gasp:b", nil) })
	const a, b = "https://192.168.1.20:8443", "https://192.168.1.21:8443"
	SetAnnouncedHosts("gasp:a", []string{a})
	SetAnnouncedHosts("gasp:b", []string{b})
	RetainAnnouncedSources(func(source string) bool { return source == "gasp:a" })
	if !OperatorTrusts(a) || OperatorTrusts(b) {
		t.Errorf("after retaining gasp:a: a=%v b=%v, want true false", OperatorTrusts(a), OperatorTrusts(b))
	}
}
