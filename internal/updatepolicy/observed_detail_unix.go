//go:build linux || darwin

package updatepolicy

import (
	"encoding/json"
	"os"

	"golang.org/x/sys/unix"
)

// Keep the original observation readable by daemons whose JSON decoder
// rejects unknown fields. Bind the companion to the atomic legacy write so
// readers ignore details left behind by a failed write or an older updater.
const observedDetailSuffix = ".detail"

type observationIdentity struct {
	Device uint64 `json:"device"`
	Inode  uint64 `json:"inode"`
	Mtime  int64  `json:"mtime_ns"`
}

func observationIdentityOf(stat unix.Stat_t) observationIdentity {
	return observationIdentity{Device: uint64(stat.Dev), Inode: uint64(stat.Ino), Mtime: stat.Mtim.Nano()}
}

type observationDetail struct {
	Base       observationIdentity `json:"base"`
	Result     string              `json:"result,omitempty"`
	EligibleAt string              `json:"eligible_at,omitempty"`
	Message    string              `json:"message,omitempty"`
}

func (scope RootScope) readObservedDetail(path string, base observationIdentity, observed *Observed) {
	raw, err := readRootFile(scope, path+observedDetailSuffix, 4<<10)
	if err != nil {
		return
	}
	var detail observationDetail
	if json.Unmarshal(raw, &detail) != nil || detail.Base != base {
		return
	}
	combined := *observed
	combined.Result, combined.EligibleAt, combined.Message = detail.Result, detail.EligibleAt, detail.Message
	if combined.validateDetail() == nil {
		*observed = combined
	}
}

func (scope RootScope) writeObservedDetail(dir *os.File, name string, base observationIdentity, observed Observed) error {
	raw, err := json.Marshal(observationDetail{
		Base: base, Result: observed.Result, EligibleAt: observed.EligibleAt, Message: observed.Message,
	})
	if err != nil {
		return err
	}
	return atomicWriteAt(dir, name+observedDetailSuffix, ".status-", raw, 0644, scope.UID, -1)
}
