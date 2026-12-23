package doctor

// The [ops] alert webhook row. It is Optional: a node with no ops key set
// reports exactly as before.
const OpsAlertWebhookID = "ops.alert_webhook"

// The closed states of an ops feature row.
const (
	OpsStateOff     = "off"
	OpsStateOK      = "ok"
	OpsStateFailing = "failing"
)

// OpsErrorCodes is the closed set of last_error values: the transport error
// classes of internal/netguard, plus "status" for an answer that is not 2xx.
// No URL, host, address or raw error is ever reported.
var OpsErrorCodes = []string{"status", "timeout", "dns", "connect", "tls", "proxy_unreachable", "onion_needs_proxy", "refused", "other"}

func opsDefinition(id string) Definition {
	def := check("ops", id, "ops.alert_webhook_url is set",
		"off (skipped) when the feature is not configured; warn (state failing) while any row's latest POST failed and is still owed, with its last error code; ok once every owed notification is delivered. The row is reported only while ops.alert_webhook_url is set",
		enumField("state", OpsStateOff, OpsStateOK, OpsStateFailing), enumField("last_error", OpsErrorCodes...))
	def.Optional = true
	return def
}
