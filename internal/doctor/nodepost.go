package doctor

import "fmt"

const NodePostID = "wallet.nodepost"

func nodePostDefinition() Definition {
	def := check("wallet", NodePostID, "only when the node advert journal has an alarm",
		"warn for a pending advert past the configured height threshold and fail for blocked journals or wallet read-back errors",
		stringField("topic"), stringField("txid"), stringField("coin"), intField("blocks"), stringField("replacement_txid"))
	def.Optional = true
	def.ReasonCodes = append(def.ReasonCodes, "journal_blocked", "recovery_interrupted", "advert_pending", "wallet_readback_failed", "tip_unknown")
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
