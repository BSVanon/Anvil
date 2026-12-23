package doctor

// CertGatePaymentsID is the [certgate.payments] readiness row: counts only,
// never an identity or a revealed certificate field.
const CertGatePaymentsID = "certgate.payments"

// CertGatePaymentsSummary is the row's one fixed detail, whatever its
// status: with paths set the handshake requests the certificate set, so
// every BRC-31 route on the node needs it, not only the gated paid routes.
const CertGatePaymentsSummary = "the node is certificate-only for BRC-31: every BRC-31 route requires the [certgate] certificate set; plain HTTP routes are unaffected"

func certGatePaymentsDefinition() Definition {
	def := check("certgate", CertGatePaymentsID, "[certgate.payments] paths is set",
		"always carries the fixed detail that the node is certificate-only for BRC-31: with `paths` set, every BRC-31 route on the node, gated or not, requires the certificate set at the handshake; fail when the gated paid routes have no certificate gate or no BRC-31 authentication, or revocation_check needs a spend watcher or revocation provider that is unavailable; ok otherwise, with the admission counters",
		intField("paths"), boolField("ready"), boolField("spend_watcher"), boolField("revocation_provider"),
		intField("verified"), intField("refused"), intField("revoked"), intField("check_errors"))
	def.Optional = true
	return def
}
