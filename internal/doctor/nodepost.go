package doctor

import "fmt"

const NodePostID = "wallet.nodepost"

func nodePostDefinition() Definition {
	def := check("wallet", NodePostID, "only when the node advert journal has an alarm",
		"warn for a pending advert past the configured height threshold and fail for blocked journals or wallet read-back errors",
		stringField("topic"), stringField("txid"), stringField("coin"), intField("blocks"), stringField("replacement_txid"), hostField("tracker"))
	def.Optional = true
	def.ReasonCodes = append(def.ReasonCodes, "journal_blocked", "recovery_interrupted", "advert_pending", "wallet_readback_failed", "tip_unknown", "legacy_advert_names_unavailable",
		"advert_parent_missing", "advert_withdrawal_lost", "advert_recovery_too_large", "advert_journal_full", "advert_tracker_not_admitted")
	return def
}

// NodePostSummary formats an operator alarm with its already checked fields.
func NodePostSummary(code Code, fields map[string]any) string {
	var summary string
	switch code {
	case "journal_blocked":
		return "node advert journal is blocked"
	case "recovery_interrupted":
		return "node advert recovery was interrupted and the wallet is blocked"
	case "legacy_advert_names_unavailable":
		if txid, ok := fields["txid"]; ok {
			return fmt.Sprintf("imported advertisement %v is held because its names could not be read; "+
				"automatic advert changes wait while it is not admitted locally; to release it, stop the node "+
				"and run anvil advert drop-import %v", txid, txid)
		}
		return "imported advertisements are held because their names could not be read"
	case "advert_parent_missing":
		return fmt.Sprintf("node advert withdrawal %v names a parent mint the journal no longer holds, so it is held; "+
			"stop the node and restore a complete copy of nodepost.json", fields["topic"])
	case "advert_withdrawal_lost":
		return fmt.Sprintf("node advert withdrawal %v for %v lost to a competing spend; advert output %v stays published "+
			"and the wallet holds it, so it is not withdrawn again until offline recovery supports releasing it",
			fields["txid"], fields["topic"], fields["coin"])
	case "advert_recovery_too_large":
		return fmt.Sprintf("node advert withdrawal %v holding coin %v is waiting: its recovered signed transaction does not "+
			"fit the journal's withdrawal limit, so it is kept, not aborted; finish other operator withdrawals and repeat",
			fields["topic"], fields["coin"])
	case "advert_journal_full":
		holding := ""
		if coin, ok := fields["coin"]; ok {
			holding = fmt.Sprintf(" holding coin %v", coin)
		}
		return fmt.Sprintf("node advert %v%s is waiting: its signed transaction does not fit the node advert "+
			"journal's 16 MiB limit, so nothing was written and it is kept, not aborted; let other advert work finish and repeat",
			fields["topic"], holding)
	case "advert_tracker_not_admitted":
		return fmt.Sprintf("tracker %v did not admit the node's advertisement within seven days, so the node stopped sending it there; "+
			"check that the tracker accepts this node's advertisements or remove it from the tracker list", fields["tracker"])
	case "wallet_readback_failed":
		summary = "node advert wallet read-back failed"
	case "advert_pending":
		summary = "node advert is still pending"
	case "tip_unknown":
		summary = "node advert is pending and the local header tip is unknown"
	default:
		return "node advert state is unavailable"
	}
	summary = fmt.Sprintf("%s for %s, txid %s, coin %s", summary, fields["topic"], fields["txid"], fields["coin"])
	if blocks, ok := fields["blocks"]; ok {
		return fmt.Sprintf("%s, %v blocks", summary, blocks)
	}
	if code == "wallet_readback_failed" {
		return summary + ", local header tip unknown"
	}
	return summary
}
