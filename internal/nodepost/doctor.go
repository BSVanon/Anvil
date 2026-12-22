package nodepost

import (
	"context"
	"github.com/BSVanon/Anvil/internal/doctor"
)

const DoctorID = doctor.NodePostID

func elapsed(tip, start uint32) uint32 {
	if tip < start {
		return 0
	}
	return tip - start
}

// Doctor reads the private journal and emits only operator-facing alarms.
func (p *Poster) Doctor(tip uint32) []doctor.Result {
	return p.doctor(&tip)
}

// DoctorUnknownTip reports the journal state when the local tip is unavailable.
func (p *Poster) DoctorUnknownTip() []doctor.Result {
	return p.doctor(nil)
}

func (p *Poster) doctor(tip *uint32) []doctor.Result {
	p.mu.Lock()
	defer p.mu.Unlock()
	j, err := p.load()
	if err != nil {
		code := doctor.Code("journal_blocked")
		if err == ErrOffline {
			code = "recovery_interrupted"
		}
		return []doctor.Result{{ID: DoctorID, Status: doctor.StatusFail, Summary: doctor.NodePostSummary(code, nil), Code: code}}
	}
	var results []doctor.Result
	for _, item := range j.Entries {
		readbackFailed := item.ReadbackFailed || p.readback[item.Key] == item.Original.TxID
		blocks := uint32(0)
		if tip != nil {
			blocks = elapsed(*tip, item.Started)
		}
		if !readbackFailed && tip != nil && (blocks < p.alarmBlocks || p.depth(context.Background(), p.shallow[item.Key]) > 0) {
			continue
		}
		status, code := doctor.StatusWarn, doctor.Code("advert_pending")
		if tip == nil {
			code = "tip_unknown"
		}
		if readbackFailed {
			status, code = doctor.StatusFail, "wallet_readback_failed"
		}
		for _, coin := range item.Original.Funding {
			fields := map[string]any{"topic": item.Key, "txid": item.Original.TxID, "coin": coin}
			if tip != nil {
				fields["blocks"] = blocks
			}
			if item.Replacement != nil {
				fields["replacement_txid"] = item.Replacement.TxID
			}
			results = append(results, doctor.Result{ID: DoctorID, Status: status, Code: code,
				Summary: doctor.NodePostSummary(code, fields), Fields: fields})
		}
	}
	return results
}
