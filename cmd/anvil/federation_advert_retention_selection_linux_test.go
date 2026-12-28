package main

import (
	"encoding/binary"
	"errors"
	"log/slog"
	"reflect"
	"slices"
	"testing"

	"github.com/BSVanon/Anvil/internal/nodepost"
	"github.com/bsv-blockchain/go-sdk/overlay"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"golang.org/x/sys/unix"
)

// Watch the real reads without adding a hook to the retention store. Close
// events separate successive opens so inotify cannot coalesce those opens.
func watchRetentionReads(t *testing.T, record string) func() int {
	t.Helper()
	fd, err := unix.InotifyInit1(unix.IN_CLOEXEC | unix.IN_NONBLOCK)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = unix.Close(fd) })
	if _, err := unix.InotifyAddWatch(fd, record, unix.IN_OPEN|unix.IN_CLOSE_NOWRITE); err != nil {
		t.Fatal(err)
	}
	return func() int {
		t.Helper()
		var events [4096]byte
		n, err := unix.Read(fd, events[:])
		if errors.Is(err, unix.EAGAIN) {
			return 0
		}
		if err != nil || n == len(events) {
			t.Fatalf("read retention watch: %d bytes, %v", n, err)
		}
		var count int
		// The watch is on a file, so these events carry no filename payload.
		for i := 0; i < n; i += unix.SizeofInotifyEvent {
			mask := binary.NativeEndian.Uint32(events[i+4:])
			if mask&unix.IN_OPEN != 0 {
				count++
			}
		}
		return count
	}
}

func TestChosenAdvertisementNamesSkipRetentionAndCycle(t *testing.T) {
	plan := publicationPlan{slap: []string{"ls_x1"}}
	t.Run("no revoke calls", func(t *testing.T) {
		f := newAdvertNameFixture(t)
		gate := newChosenMintGate(nil, nil, f.gate)
		if _, err := chosenAdvertisementTransactions(f.adv, plan, gate); err != nil {
			t.Fatal(err)
		}
		if len(f.adv.revokeCalls) != 0 {
			t.Fatalf("ineligible-only chosen cycle made revoke calls: %v", f.adv.revokeCalls)
		}
	})

	f := newAdvertNameFixture(t)
	limited := f.adv.limited
	limited.Advertiser = newAdvertSeed(t).node("https://node.example", nil)
	reads := watchRetentionReads(t, wireAdvertNameRetention(t, &limited))
	gate := newChosenMintGate(nil, nil, f.gate)
	f.gate.noteFunding(true, true)
	state := f.gate.st
	t.Cleanup(f.gate.EndCycle)
	// A closed cycle detects a stray StartCycle. An open cycle also detects
	// a StartCycle/EndCycle pair that would close the caller's cycle.
	for _, cycleOpen := range []bool{false, true} {
		if cycleOpen {
			f.gate.StartCycle()
		}
		txs, err := chosenAdvertisementTransactions(limited, plan, gate)
		if n := reads(); n != 2 || f.gate.cycle != cycleOpen {
			t.Errorf("retention reads=%d (want only the two surplus withdrawal checks), mint cycle open=%t (want %t)", n, f.gate.cycle, cycleOpen)
		}
		if err != nil || len(txs) != 0 || len(f.created) != 0 || len(f.reserves) != 0 || len(f.commits) != 0 ||
			len(f.rollbacks) != 0 || f.trips != 0 || f.gateChecks != 0 ||
			!reflect.DeepEqual(f.gate.st, state) || !f.gate.fundingUnavailable || !f.gate.fundingUnconfirmed {
			t.Fatalf("ineligible-only chosen cycle: txs=%v err=%v create=%v reserve=%v trips=%d gate=%d",
				txs, err, f.created, f.reserves, f.trips, f.gateChecks)
		}
	}
}

func TestJournalAdvertisementNamesSkipMintAndKeepExactWithdrawal(t *testing.T) {
	f := newAdvertNameFixture(t)
	seed := newAdvertSeed(t)
	var revokes [][]transaction.Outpoint
	limited := f.adv.limited
	limited.Advertiser = seed.node("https://node.example", &revokes)
	reads := watchRetentionReads(t, wireAdvertNameRetention(t, &limited))
	eng := seedEngine(limited.Advertiser, limited.HostingURL, []string{"tm_x1"}, nil)
	eng.Advertiser = limited
	if advertGateFor(eng.Advertiser) != f.gate {
		t.Fatal("journal fixture lost its mint gate")
	}
	poster := nodepost.Open(t.TempDir(), 2, nodepost.Dependencies{})
	actions := openAutomaticAdverts("", poster, nil, nil, advertFundingProofs{})
	if err := syncJournalAdvertisements(t.Context(), eng, actions, slog.Default()); err != nil {
		t.Fatal(err)
	}
	if n := reads(); n != 1 {
		t.Errorf("retention reads=%d, want only the existing journal withdrawal check", n)
	}
	if len(f.reserves) != 0 || len(f.created) != 0 || f.gateChecks != 0 || f.trips != 0 || len(revokes) != 0 {
		t.Fatalf("ineligible journal create=%v reserve=%v trips=%d gate=%d revokes=%v", f.created, f.reserves, f.trips, f.gateChecks, revokes)
	}

	gone := seed.mint(limited.Advertiser, overlay.ProtocolSHIP, "tm_gone")
	reconcileWithdrawal := func() {
		t.Helper()
		if err := syncJournalAdvertisements(t.Context(), eng, actions, slog.Default()); !errors.Is(err, errSeedRevoke) {
			t.Fatalf("journal reconcile withdrawal: %v", err)
		}
		if len(revokes) != 1 || !slices.Equal(revokes[0], []transaction.Outpoint{gone}) {
			t.Fatalf("journal reconcile revokes = %v, want %s", revokes, gone.String())
		}
	}
	reconcileWithdrawal()
	if len(f.created) != 0 || len(f.reserves) != 0 || len(f.commits) != 0 || len(f.rollbacks) != 0 ||
		f.gateChecks != 0 || f.trips != 0 || f.gate.cycle || f.gate.granted {
		t.Fatalf("withdrawal-only journal creates=%v reservations=%v commits=%v rollbacks=%v trips=%d gate=%d cycle=%t granted=%t",
			f.created, f.reserves, f.commits, f.rollbacks, f.trips, f.gateChecks, f.gate.cycle, f.gate.granted)
	}

	// The recording wallet refuses the spend, leaving tm_gone for the mixed pass.
	revokes = nil
	eng.RegisterTopicManager("tm_keep", stubTopic{})
	reconcileWithdrawal()
	if !reflect.DeepEqual(f.created, [][]string{{"SHIP:tm_keep"}}) || !slices.Equal(f.reserves, []int{1}) ||
		!slices.Equal(f.commits, []int{1}) || len(f.rollbacks) != 0 {
		t.Fatalf("mixed journal creates=%v reservations=%v commits=%v rollbacks=%v", f.created, f.reserves, f.commits, f.rollbacks)
	}
}
