package nodepost

import (
	"context"
	"slices"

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
	row := func(status doctor.Status, code doctor.Code, fields map[string]any) {
		results = append(results, doctor.Result{ID: DoctorID, Status: status, Code: code,
			Summary: doctor.NodePostSummary(code, fields), Fields: fields})
	}
	for _, item := range j.Entries {
		switch {
		case item.LegacyNamesUnavailable():
			row(doctor.StatusWarn, "legacy_advert_names_unavailable", map[string]any{"txid": item.Outcome})
		case Orphaned(j.Entries, item):
			// An incomplete restore: restore a complete copy of the journal.
			row(doctor.StatusFail, "advert_parent_missing", map[string]any{"topic": item.Key})
		case item.Lost():
			txid := item.Original.TxID
			if item.Kind == LegacyDelivery {
				txid = item.Outcome
			}
			for _, outpoint := range item.lostOutpoints() {
				row(doctor.StatusWarn, "advert_withdrawal_lost", map[string]any{"topic": item.Key, "txid": txid, "coin": outpoint})
			}
		}
		// A held intent can also be refused for its size; both reasons show.
		// The reason is keyed by the held entry: one row per coin it holds,
		// reserved or withdrawn, or one row naming only the entry.
		for _, held := range []struct {
			code    doctor.Code
			refused string
		}{{"advert_recovery_too_large", p.tooLarge[item.Key]}, {"advert_journal_full", p.journalFull[item.Key]}} {
			if item.Stage != StageIntent || held.refused == "" || item.Intent.Reference != held.refused {
				continue
			}
			coins := slices.Clone(item.Intent.Reserved)
			for _, coin := range item.Intent.Outpoints {
				if !slices.Contains(coins, coin) {
					coins = append(coins, coin)
				}
			}
			if len(coins) == 0 {
				row(doctor.StatusWarn, held.code, map[string]any{"topic": item.Key})
			}
			for _, coin := range coins {
				row(doctor.StatusWarn, held.code, map[string]any{"topic": item.Key, "coin": coin})
			}
		}
	}
	for _, item := range j.Entries {
		if item.Stage != StageSigned {
			continue
		}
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
	for _, host := range p.notAdmittedHosts() {
		row(doctor.StatusWarn, "advert_tracker_not_admitted", map[string]any{"tracker": host})
	}
	return results
}
