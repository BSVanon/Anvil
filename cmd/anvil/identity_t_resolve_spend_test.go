package main

import (
	"net/http"
	"slices"
)

type identityTSpendWitness struct {
	calls  func() []identityTSpendReply
	start  int
	point  string
	branch string
}

func (f *identityTResolveFixture) observeSpend(slot uint32, branch string) identityTSpendWitness {
	return identityTSpendWitness{f.spendCalls, len(f.spendCalls()), identityTPoint(f.funding, slot*2).String(), branch}
}

func (w identityTSpendWitness) saw(match func(identityTSpendReply) bool) bool {
	return slices.ContainsFunc(w.calls()[w.start:], func(call identityTSpendReply) bool {
		return call.point == w.point && match(call)
	})
}

func (w identityTSpendWitness) confirmed() error {
	return faultCheckRule("RR10", "provider did not supply the original branch spend", w.saw(func(call identityTSpendReply) bool {
		return call.branch == w.branch && call.status == http.StatusOK
	}))
}

func (w identityTSpendWitness) retained() error {
	return faultCheckRule("RR10", "same-branch resolve walked providers again", !w.saw(func(identityTSpendReply) bool { return true }))
}

func (w identityTSpendWitness) rechecked() error {
	return faultCheckRule("RR10", "orphaned revocation was never rechecked on the fork", w.saw(func(call identityTSpendReply) bool {
		return call.branch != "" && call.branch != w.branch && call.status == http.StatusServiceUnavailable
	}))
}
