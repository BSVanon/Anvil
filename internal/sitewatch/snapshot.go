package sitewatch

import (
	"slices"

	"github.com/BSVanon/Anvil/internal/doctor"
)

type VersionState string

const (
	Baseline    VersionState = "baseline"
	New         VersionState = "new_version"
	Acked       VersionState = "acked"
	Expired     VersionState = "expired"
	Reset       VersionState = "reset"
	Unavailable VersionState = "unavailable"
)

type Version struct {
	Name, Origin, Latest, Acked string
	Seq                         int
	Epoch                       uint64
	Unacked                     []string
	State                       VersionState
	Code                        doctor.Code
	// AlertKey is empty on a settled version with no previous delivery.
	AlertKey string
	read     latestRead
}

type readView struct {
	versions []Version
	receipts map[string]receipt
}

func (s *Store) Snapshot() []Version {
	versions := slices.Clone(s.view.Load().versions)
	for i := range versions {
		v := &versions[i]
		v.Unacked = slices.Clone(v.Unacked)
		// Preserve the Store's unavailable projection for callers of Snapshot.
		if v.read.failure != "" {
			v.State, v.Code = Unavailable, v.read.failure
			v.AlertKey = doctor.AlertKey("site", v.Name)
		}
	}
	return versions
}

func (s *Store) publish() {
	view := &readView{receipts: s.writtenReceipts}
	for _, name := range s.names {
		state := s.file.Sites[name]
		version := Version{Name: name, Origin: s.origins[name], Latest: state.LastSeen,
			Acked: state.Acked, Seq: state.Seq, Epoch: state.Epoch, Unacked: state.Unacked, read: s.latestReads[name]}
		switch {
		case state.Origin == "":
			version.State = Unavailable
		case state.Acked == "":
			version.State = Reset
		case state.Expired:
			version.State = Expired
		case len(state.Unacked) != 0:
			version.State = New
		case state.Epoch != 0:
			version.State = Acked
		default:
			version.State = Baseline
		}
		_, delivered := s.file.Delivered[versionSubject(name)]
		if version.State == New || version.State == Reset || version.State == Unavailable || delivered {
			version.AlertKey = doctor.AlertKey("site", name)
		}
		_, holdStarted := s.holdFrom(name, state)
		switch {
		case s.versionUnsure:
			version.Code = "state_unsure"
		case s.pendingDelivery[versionSubject(name)]:
			version.Code = "delivery_unwritten"
		case s.pendingState[name] != 0 && s.dirty:
			version.Code = "state_unwritten"
		case version.State == New && !holdStarted && elapsed(s.now().Unix(), state.NewSince, s.hold):
			version.Code = "alert_undelivered"
		}
		view.versions = append(view.versions, version)
	}
	s.view.Store(view)
}
