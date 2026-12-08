package wallet

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/wdk"
)

// overrideFunc, a func type, and pointerOverride, a pointer type, are
// StatusOverride shapes whose typed nil panics when called.
type overrideFunc func(string) (wdk.TxStatusDetail, bool)

func (f overrideFunc) StatusFor(txid string) (wdk.TxStatusDetail, bool) { return f(txid) }

type pointerOverride struct{ verdicts statusVerdicts }

func (p *pointerOverride) StatusFor(txid string) (wdk.TxStatusDetail, bool) {
	verdict, ok := p.verdicts[txid]
	return verdict, ok
}

type panickyOverride struct{}

func (panickyOverride) StatusFor(string) (wdk.TxStatusDetail, bool) { panic("override exploded") }

// overrideServices is a services with a probe that sights txid, so a call
// that falls through the override would answer "known".
func overrideServices(t *testing.T, sats uint64) (*AnvilServices, *fakeEvidence, string) {
	t.Helper()
	svc := tmpServices(t)
	evidence := newFakeEvidence()
	svc.setChainEvidence(evidence)
	txid := statusTestTx(t, sats).TxID().String()
	evidence.set(txid, arcSaid("SEEN_ON_NETWORK"), wocSaw())
	return svc, evidence, txid
}

func requireNoUpstream(t *testing.T, evidence *fakeEvidence) {
	t.Helper()
	if probes, fetches := evidence.counts(); probes != 0 || fetches != 0 {
		t.Fatalf("probed %d and fetched %d times past the override", probes, fetches)
	}
}

// B1: an override answer outside mined (depth >= 1), known (no depth or 0)
// and unknown (no depth) fails the call. It never falls through to the probe,
// which would answer "known", and never reads as "known".
func TestStatusOverrideRefusesBadShapes(t *testing.T) {
	refused := map[string]wdk.TxStatusDetail{
		"empty status":            {},
		"failed":                  {Status: "failed"},
		"garbage":                 {Status: "garbage"},
		"upper-case MINED":        {Status: "MINED", Depth: intPtr(3)},
		"mined without depth":     {Status: "mined"},
		"mined at depth 0":        {Status: "mined", Depth: intPtr(0)},
		"mined at negative depth": {Status: "mined", Depth: intPtr(-1)},
		"known at depth 5":        {Status: "known", Depth: intPtr(5)},
		"unknown at depth 0":      {Status: "unknown", Depth: intPtr(0)},
		"unknown at depth 3":      {Status: "unknown", Depth: intPtr(3)},
	}
	for name, verdict := range refused {
		t.Run(name, func(t *testing.T) {
			svc, evidence, txid := overrideServices(t, 120)
			svc.SetStatusOverride(statusVerdicts{txid: verdict})
			if err := requireStatusError(t, svc, txid); !errors.Is(err, errOverrideShape) {
				t.Fatalf("error %v, want the shape refusal", err)
			}
			requireNoUpstream(t, evidence)
		})
	}
}

// B1: one refused answer fails the whole call, even beside an accepted one.
func TestStatusOverrideBadShapeFailsWholeCall(t *testing.T) {
	svc, _, good := overrideServices(t, 121)
	bad := statusTestTx(t, 122).TxID().String()
	svc.SetStatusOverride(statusVerdicts{good: {Status: "unknown"}, bad: {Status: "failed"}})
	result, err := svc.GetStatusForTxIDs(context.Background(), []string{good, bad})
	if !errors.Is(err, errOverrideShape) || result != nil {
		t.Fatalf("status = %+v, %v; want the shape refusal and no result", result, err)
	}
}

// B1: the accepted shapes answer as given, with TxID the normalised key and
// the depth copied, so the override's own value is never shared.
func TestStatusOverrideAcceptedShapes(t *testing.T) {
	svc, evidence, txid := overrideServices(t, 123)
	verdicts := statusVerdicts{}
	svc.SetStatusOverride(verdicts)
	cases := []struct {
		verdict   wdk.TxStatusDetail
		want      string
		wantDepth *int
	}{
		{wdk.TxStatusDetail{Status: "mined", Depth: intPtr(1)}, "mined", intPtr(1)},
		{wdk.TxStatusDetail{TxID: "other", Status: "mined", Depth: intPtr(9)}, "mined", intPtr(9)},
		{wdk.TxStatusDetail{Status: "known"}, "known", nil},
		{wdk.TxStatusDetail{Status: "known", Depth: intPtr(0)}, "known", intPtr(0)},
		{wdk.TxStatusDetail{TxID: "other", Status: "unknown"}, "unknown", nil},
	}
	for _, c := range cases {
		verdicts[txid] = c.verdict
		requireStatusDetail(t, svc, strings.ToUpper(txid), c.want, c.wantDepth)
	}
	depth := 3
	verdicts[txid] = wdk.TxStatusDetail{Status: "mined", Depth: &depth}
	result, err := svc.GetStatusForTxIDs(context.Background(), []string{txid})
	if err != nil {
		t.Fatal(err)
	}
	*result.Results[0].Depth = 99
	if depth != 3 {
		t.Fatal("the answer shares the override's depth")
	}
	requireNoUpstream(t, evidence)
}

// A mined override over a stored proof that passes the check answers the
// override's verdict.
func TestStatusOverrideMinedOverCheckedProof(t *testing.T) {
	fx := newMinedFixture(t, false)
	storeStatusBEEF(t, fx.svc, fx.beef)
	requireStatusDetail(t, fx.svc, fx.txid, "mined", intPtr(1))
	fx.svc.SetStatusOverride(statusVerdicts{fx.txid: {Status: "mined", Depth: intPtr(7)}})
	requireStatusDetail(t, fx.svc, fx.txid, "mined", intPtr(7))
}

// B2: SetStatusOverride treats a typed nil (a nil pointer, map or func of a
// type that implements StatusOverride) as removal, through the services and
// the wallet both, so the probe answers.
func TestStatusOverrideTypedNilRemoves(t *testing.T) {
	svc, _, txid := overrideServices(t, 124)
	nw := &NodeWallet{services: svc}
	setters := map[string]func(StatusOverride){"services": svc.SetStatusOverride, "wallet": nw.SetStatusOverride}
	typedNils := map[string]StatusOverride{
		"pointer": (*pointerOverride)(nil),
		"map":     statusVerdicts(nil),
		"func":    overrideFunc(nil),
	}
	for setter, set := range setters {
		for kind, typedNil := range typedNils {
			svc.SetStatusOverride(statusVerdicts{txid: {Status: "unknown"}})
			requireStatusDetail(t, svc, txid, "unknown", nil)
			set(typedNil)
			if svc.statusOverride.Load() != nil {
				t.Fatalf("%s: a typed nil %s was stored as the override", setter, kind)
			}
			requireStatusDetail(t, svc, txid, "known", intPtr(0))
		}
	}
}

// B2: an override that panics, or a typed nil that reached the slot without
// SetStatusOverride, fails the call with an error. No panic escapes and no
// probe runs.
func TestStatusOverridePanicIsAnError(t *testing.T) {
	overrides := map[string]StatusOverride{
		"panics":          panickyOverride{},
		"typed nil ptr":   (*pointerOverride)(nil),
		"typed nil func":  overrideFunc(nil),
		"panics via func": overrideFunc(func(string) (wdk.TxStatusDetail, bool) { panic("boom") }),
	}
	for name, override := range overrides {
		t.Run(name, func(t *testing.T) {
			svc, evidence, txid := overrideServices(t, 125)
			svc.statusOverride.Store(&statusOverrideSlot{override: override})
			if err := requireStatusError(t, svc, txid); !errors.Is(err, errOverridePanic) {
				t.Fatalf("error %v, want the override failure", err)
			}
			requireNoUpstream(t, evidence)
		})
	}
}
