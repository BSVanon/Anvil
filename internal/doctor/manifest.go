package doctor

// FieldType is the JSON representation accepted for one result field.
type FieldType string

const (
	FieldBool        FieldType = "boolean"
	FieldInteger     FieldType = "integer"
	FieldNumber      FieldType = "number"
	FieldString      FieldType = "string"
	FieldStringArray FieldType = "string_array"
	FieldHost        FieldType = "host"
	FieldEndpoint    FieldType = "endpoint"
	FieldIPArray     FieldType = "ip_array"
	FieldTimestamp   FieldType = "timestamp"
	// FieldLogTemplate is a normalised operator log template: printable text
	// with values already replaced, bounded in length, holding no path.
	FieldLogTemplate FieldType = "log_template"
)

// FieldSchema is the complete public JSON contract for one optional field.
// Nullable is distinct from omission. Enum is empty for an unrestricted type.
type FieldSchema struct {
	Name     string
	Type     FieldType
	Nullable bool
	Enum     []string
}

// Definition is the executable contract for one stable check family. The
// collector uses FallbackCode when no observer supplied a result, and the
// boundary validates Fields and ReasonCodes before serialization.
type Definition struct {
	Section       string
	ID            string
	Applicability string
	StatusRule    string
	RootOnly      bool
	Optional      bool
	FallbackCode  Code
	Fields        []FieldSchema
	ReasonCodes   []Code
}

var standardReasonCodes = []Code{
	CodeNotApplicable, CodeNotConfigured, CodeUnavailable,
	CodeTimeout, CodeInvalidResult, CodeRedacted,
}

func boolField(name string) FieldSchema     { return FieldSchema{Name: name, Type: FieldBool} }
func intField(name string) FieldSchema      { return FieldSchema{Name: name, Type: FieldInteger} }
func numberField(name string) FieldSchema   { return FieldSchema{Name: name, Type: FieldNumber} }
func stringField(name string) FieldSchema   { return FieldSchema{Name: name, Type: FieldString} }
func hostField(name string) FieldSchema     { return FieldSchema{Name: name, Type: FieldHost} }
func endpointField(name string) FieldSchema { return FieldSchema{Name: name, Type: FieldEndpoint} }
func ipArrayField(name string) FieldSchema  { return FieldSchema{Name: name, Type: FieldIPArray} }
func timeField(name string) FieldSchema     { return FieldSchema{Name: name, Type: FieldTimestamp} }
func templateField(name string) FieldSchema { return FieldSchema{Name: name, Type: FieldLogTemplate} }
func enumField(name string, values ...string) FieldSchema {
	return FieldSchema{Name: name, Type: FieldString, Enum: values}
}
func nullableBoolField(name string) FieldSchema {
	return FieldSchema{Name: name, Type: FieldBool, Nullable: true}
}

func check(section, id, applicability, rule string, fields ...FieldSchema) Definition {
	return Definition{
		Section: section, ID: id, Applicability: applicability, StatusRule: rule,
		FallbackCode: CodeUnavailable, Fields: fields,
		ReasonCodes: append([]Code(nil), standardReasonCodes...),
	}
}

func rootCheck(section, id, rule string, fields ...FieldSchema) Definition {
	def := check(section, id, "a fresh authenticated root observation exists", rule, fields...)
	def.RootOnly = true
	return def
}

var manifest = []Definition{
	check("api", "api.auth_token", "configuration is loaded", "warn when no operator token is configured", boolField("present")),
	check("api", "api.cors", "the local API is running", "warn when the status route does not answer CORS"),
	check("api", "api.reachable", "configuration is loaded", "fail when the local API is unavailable"),
	check("arc", "arc.policy", "ARC is enabled", "warn when the enabled ARC policy is unavailable", boolField("enabled")),
	check("automatic_update", "automatic_update.desired_state", "the data directory is readable", "fail for unsafe or invalid desired state"),
	rootCheck("automatic_update", "automatic_update.drop_ins", "root-only without a root observation"),
	rootCheck("automatic_update", "automatic_update.generation", "root-only without a root observation"),
	rootCheck("automatic_update", "automatic_update.node_agreement", "root-only without a root observation"),
	rootCheck("automatic_update", "automatic_update.observation", "root-only without a root observation"),
	rootCheck("automatic_update", "automatic_update.remediation", "root-only because it mutates root-owned state"),
	check("automatic_update", "automatic_update.trusted_key", "the running binary can load its trust anchors", "fail when the compiled trusted key is unavailable"),
	rootCheck("automatic_update", "automatic_update.units", "root-only because systemd is outside daemon authority"),
	rootCheck("binary", "binary.version_match", "root-only because the installed binary is root-owned", stringField("unit")),
	check("brc121", "brc121.journal", "BRC-121 is offered", "fail for an unreadable, invalid, or full journal"),
	check("brc121", "brc121.offered", "payments are configured", "warn when the authenticated offer cannot be checked", boolField("enabled")),
	check("bsv", "bsv.any_peer", "at least one BSV peer is configured", "fail when every configured peer is unresolved", intField("count")),
	networkDefinition(),
	check("bsv", "bsv.peer", "a BSV peer is configured", "warn for an unresolved peer", endpointField("host")),
	certGatePaymentsDefinition(),
	check("channels", "channels.earnings_refused", "channels are enabled", "warn when the earnings wallet has refused a closed channel's node output", intField("count")),
	check("channels", "channels.near_lock", "channels are enabled", "warn when a close is unconfirmed with fewer than 6 blocks to its refund lock", intField("count")),
	check("channels", "channels.overdue", "channels are enabled", "warn when a channel past its close height has no close broadcast", intField("count")),
	check("channels", "channels.recheck", "channels are enabled", "warn when a kept deposit proof awaits the header chain or an awaiting channel carries an accepted update", intField("count"), intField("with_update")),
	check("channels", "channels.scheduler", "channels are enabled", "warn when the close scheduler is not running", boolField("running")),
	check("channels", "channels.stale_tip", "channels are enabled", "warn when the header tip is older than channels.stale_tip_minutes, so paid channel updates are refused", boolField("stale"), intField("age_minutes")),
	check("channels", "channels.terminal", "channels are enabled", "closed channel records kept until channels.terminal_keep_blocks after their close confirmed", intField("count")),
	check("channels", "channels.write_uncertain", "channels are enabled", "warn when a channel record is unavailable until restart", intField("count")),
	check("config", "config.declared_topic", "configuration is loaded", "one result for each loaded or refused declaration", stringField("item"), stringField("code"), stringField("topic"), stringField("mode"), boolField("ship_advertisable")),
	check("config", "config.deprecated_proof_scheme", "configuration is loaded", "warn when removed proof settings remain", intField("count")),
	rootCheck("config", "config.file_secret", "root-only because it reads the node config file; fail when that file sets a secret and another account can read it"),
	check("config", "config.load", "always", "fail when configuration cannot be loaded"),
	restartScheduledDefinition(),
	check("config", "config.warnings", "configuration is loaded", "warn when configuration has recorded warnings", intField("count")),
	check("content", "content.origin_cap", "content runtime state is available", "warn when configured origins exceed the cap", intField("count")),
	check("content", "content.isolated_host", "content.isolated_host is configured", "warn when wildcard DNS, TLS, routing, access control, or node identity prevents confirmation", hostField("host"), enumField("state", ContentIsolationStateConfirmed, ContentIsolationStateRedirect, ContentIsolationStateAccessControlled, ContentIsolationStateIdentityMismatch, ContentIsolationStateUnreachable)),
	check("content", "content.scan_incomplete", "content runtime state is available", "warn when a content scan is incomplete", intField("count")),
	check("content", "content.scoped_empty", "content serving mode is scoped", "warn when scoped serving has no scope"),
	check("content", "content.serving", "configuration is loaded", "ok for the configured serving mode", enumField("mode", "all", "scoped", "off")),
	check("data_dir", "data_dir.envelopes", "configuration is loaded", "fail when the directory is absent", boolField("present")),
	check("data_dir", "data_dir.headers", "configuration is loaded", "fail when the directory is absent", boolField("present")),
	check("data_dir", "data_dir.invoices", "a wallet is configured", "fail when the directory is absent", boolField("present")),
	check("data_dir", "data_dir.overlay", "configuration is loaded", "fail when the directory is absent", boolField("present")),
	check("data_dir", "data_dir.owner", "the daemon account is available", "warn when ownership differs from the daemon user", boolField("matches_daemon")),
	rootCheck("data_dir", "data_dir.private", "root-only because it reads the data directory modes; fail when the data directory or a child directory owned by the node user can be read by another account"),
	check("data_dir", "data_dir.proofs", "configuration is loaded", "fail when the directory is absent", boolField("present")),
	check("data_dir", "data_dir.wallet", "a wallet is configured", "fail when the directory is absent", boolField("present")),
	check("disk", "disk.space", "the path is configured", "warn when space cannot be inspected", enumField("path_kind", "data_dir", "tx_folder"), intField("total_bytes"), intField("available_bytes"), numberField("used_percent")),
	check("dns", "dns.resolution", "a gateway DNS host is configured", "warn on lookup failure or address mismatch", hostField("host"), ipArrayField("a"), ipArrayField("aaaa"), hostField("cname"), nullableBoolField("matches_api_host"), boolField("stale"), intField("omitted_count")),
	rootObservationDefinition(),
	check("envelope", "envelope.store", "the envelope store is configured", "fail when the local envelope store does not answer"),
	check("federation", "federation.advert_url", "the SHIP/SLAP publication loop is configured to run", "warn when node.public_url is not advertisable, the advert journal is unavailable, an eligible funding coin awaits confirmation, verified mint funding is unavailable or the mint failure streak is at least three", endpointField("public_url"), boolField("advertisable"), templateField("paused_reason"), intField("failure_streak"), timeField("next_allowed")),
	check("gateway", "gateway.acme_dir_mode", "gateway mode is enabled and the cache exists", "fail when the cache mode is not 0700", boolField("compliant")),
	check("gateway", "gateway.acme_dir_owner", "gateway mode is enabled and the daemon account is available", "fail when the cache owner differs from the daemon user", boolField("matches_daemon")),
	check("gateway", "gateway.acme_replication", "gateway mode is enabled", "warn when no allowed peer can replicate challenges", intField("count")),
	check("gateway", "gateway.acme_tos", "gateway mode is enabled", "warn until ACME terms are accepted", boolField("accepted")),
	check("gateway", "gateway.allowed_peers", "gateway mode is enabled", "warn when a gateway mesh is open with no allowed peers", intField("count")),
	check("gateway", "gateway.api_ips", "gateway mode is enabled and an API IP is configured", "warn when the IP is absent from local interfaces or interfaces cannot be read, and fail when the IP is not public", hostField("ip")),
	check("gateway", "gateway.ip_cert", "gateway IP ACME is enabled", "fail when terms are unaccepted or a certificate is missing or invalid; warn under 48 hours or after renewal fails", hostField("ip"), boolField("present"), timeField("not_after"), enumField("last_renewal_error", RenewalErrorCodes...), boolField("acme_tos_accepted")),
	check("gateway", "gateway.certificate", "gateway mode and a host are configured", "warn when absent or renewal failed; fail when expired", hostField("host"), boolField("present"), timeField("not_after"), enumField("last_renewal_error", RenewalErrorCodes...)),
	gatewaySiteConfigDefinition(),
	check("gateway", "gateway.content_scope", "gateway mode is enabled", "warn for an unrestricted gateway scope", enumField("mode", "site", "any")),
	check("gateway", "gateway.scope_truncated", "gateway mode is enabled", "warn when a cached site scope hit a walk limit", stringField("origin"), enumField("limit", "depth", "outpoints", "bytes"), intField("value")),
	check("gateway", "gateway.default_header_fallback", "gateway mode is enabled", "warn when a closed gateway retains the public fallback", boolField("present")),
	check("gateway", "gateway.enabled", "configuration is loaded", "ok for the configured state", boolField("enabled")),
	check("gateway", "gateway.mode", "configuration is loaded", "ok for the configured node mode", enumField("mode", "standard", "gateway")),
	check("gateway", "gateway.named_peers", "gateway mode is enabled", "warn when a gateway has no named overlay peers", intField("count")),
	check("gateway", "gateway.ordfs_txt", "gateway mode and a domain site are configured", "warn when a site has no usable ORDFS TXT record", hostField("host")),
	check("gateway", "gateway.port_443", "gateway mode is enabled", "fail when configured but unbound", boolField("configured"), boolField("bound")),
	check("gateway", "gateway.port_80", "gateway mode is enabled", "fail when configured but unbound", boolField("configured"), boolField("bound")),
	check("gateway", "gateway.public_url", "gateway mode is enabled", "published_by names each path that publishes node.public_url beyond this node's own answers (ship_slap_adverts, uhrp_file_adverts, public_mesh_view, peer_exchange, push_subject); warn only on a node meant to be closed (named peers, unlisted or mesh.closed) where a path it did not choose (public_mesh_view, peer_exchange, push_subject) is on, naming those in not_chosen; ok otherwise", boolField("present"), FieldSchema{Name: "published_by", Type: FieldStringArray}, FieldSchema{Name: "not_chosen", Type: FieldStringArray}),
	check("gateway", "gateway.sites_file", "gateway mode is enabled", "warn when the live site set is unavailable", intField("count")),
	check("headers", "headers.checkpoint", "the header store is configured", "fail when checkpoint integrity is damaged"),
	check("headers", "headers.height", "the header store is configured", "ok when the local header height is readable", intField("height")),
	check("headers", "headers.prev_hash_mismatch", "the header store is configured", "fail when linkage damage is detected"),
	check("headers", "headers.rules_damage", "the header store is configured", "fail when stored headers violate enforced rules"),
	check("headers", "headers.rules_enforced", "configuration is loaded", "warn when header rules are not enforced", boolField("enabled")),
	check("headers", "headers.sync_lag", "the header store is configured", "warn when headers are out of sync (stale last sync or tip mismatch)", intField("seconds")),
	check("good_neighbour", "good_neighbour.outbound", "outbound monitoring is available", "fail for a tripped limit, duplicate advert, or remote refusal alarm", intField("duplicates"), boolField("limit_tripped"), boolField("refusal_alert")),
	check("good_neighbour", "good_neighbour.repeated_logs", "outbound monitoring is available", "warn when log templates repeat", intField("count"), templateField("template")),
	check("identity", "identity.wif", "configuration is loaded", "warn when identity material is not configured", boolField("present")),
	check("mempool", "mempool.monitor", "a mempool monitor is configured", "warn only when the configured monitor is disconnected"),
	check("mesh", "mesh.live_peers", "the operator count or a published public count is available", "warn at zero when seeds are configured. The CLI public fallback leaves the count unavailable on closed or unlisted nodes", intField("count")),
	peerSilenceDefinition(),
	check("mesh", "mesh.seed", "a mesh seed is configured", "warn when the API probe fails, using a host-matched named peer or header fallback if configured", endpointField("seed")),
	check("mesh", "mesh.seed_scheme", "configuration is loaded", "warn for non-wss seeds on a standard node", intField("count")),
	check("mesh", "mesh.seeds", "configuration is loaded", "warn when no seeds are configured", intField("count")),
	check("net", "net.local_endpoints", "net.proxy_mode is all", "warn when a configured endpoint is a loopback or LAN address, which the proxy refuses", intField("count")),
	check("net", "net.onion_endpoints", "configuration is loaded", "warn when a .onion endpoint is configured with no proxy to reach it; unreachable counts those endpoints", intField("unreachable")),
	check("net", "net.proxy_answering", "a proxy mode uses a configured proxy", "warn when the proxy does not answer a SOCKS5 greeting", boolField("answering")),
	check("net", "net.proxy_mode", "configuration is loaded", "warn when onion has no proxy, or a proxy is set while the mode is off", enumField("mode", "off", "onion", "all"), boolField("proxy_set")),
	check("ohttp", "ohttp.key_unreadable", "OHTTP is enabled", "fail when the key file cannot be read or decoded"),
	opsDefinition(OpsAlertWebhookID),
	check("overlay", "overlay.declared_quota", "at least one declared topic is loaded", "warn for each topic at or over overlay.topic_quota_warn_percent, with a distinct refusal warning at overlay.topic_max_bytes; unavailable for a topic with no stored-size count", stringField("topic"), intField("used_percent")),
	declaredAdvertRetentionCheck(),
	declaredReindexCheck(),
	lookupIndexIncompleteCheck(),
	identityEvidenceCheck(),
	identityIndexCheck(),
	indexCompletionPendingCheck(),
	indexCompletionAbandonedCheck(),
	check("overlay", "overlay.lookup_notify", "overlay runtime state is available", "warn for recent errors; fail when sustained", intField("count")),
	check("overlay", "overlay.member_peer", "named peers are configured", "warn for a refused or unhealthy member peer"),
	check("overlay", "overlay.member_sync", "named peers are configured", "warn when named-peer synchronization is unhealthy"),
	check("overlay", "overlay.stored_beef", "overlay storage is running", "warn while a read since the node started found a stored BEEF record it could not decode", intField("count")),
	check("overlay", "overlay.uhrp_legacy", "overlay is running", "always ok; never warns or fails, so it never raises the alert webhook; legacy_submits counts current submits that admitted a legacy UHRP advert since the node started (not GASP or history), and the summary says so while it is above zero", intField("legacy_submits")),
	check("payment_paths", "payment_paths.arc_enabled", "payments are configured", "warn when priced paths are configured without ARC", boolField("enabled")),
	check("payment_paths", "payment_paths.discovery", "at least one route quotes a positive price to a non-operator. Otherwise skipped as not configured", "OK when every such route is covered by a positive or varying price entry or matching template. Warn when any is missing", boolField("present")),
	check("payments", "payments.brc105_recovery", "BRC-105 payments are taken", "warn while a BRC-105 payment record left by a stop or an unfinished insertion is not yet inserted into earnings; each scan tick retries"),
	rootCheck("process", "process.orphan", "root-only because process inspection and signaling are outside daemon authority"),
	check("spv", "spv.invalid", "the proof validator is configured", "warn when invalid proofs were observed", intField("count")),
	check("spv", "spv.proofs_stored", "the proof store is configured", "ok when the proof count is readable", intField("count")),
	check("status", "status.warning", "local runtime warnings are observable", "one warn row per current warning; one ok row when none", stringField("item")),
	check("storage", "storage.cap_exceeds_disk", "storage is enabled", "warn when storage.max_bytes is more than free disk plus stored bytes", intField("max_bytes"), intField("limit_bytes")),
	check("storage", "storage.blocklist", "storage is enabled", "fail when the operator hash blocklist could not be read or decoded"),
	check("storage", "storage.draining", "storage is enabled", "ok with the current drain state and write access mode", intField("files"), intField("last_expiry"), stringField("reason"), stringField("allow")),
	check("storage", "storage.floor_reached", "storage is enabled", "warn when free disk less reserved bytes is at or under storage.min_free_bytes", intField("free_bytes"), intField("floor_bytes")),
	check("storage", "storage.public_url_missing", "storage is enabled", "warn when node.public_url is not an HTTPS base URL"),
	check("storage", "storage.price_zero", "storage is enabled", "ok at any price; carries storage.price_per_gb_month_sats, and 0 is noted as the operator's subsidy, never a warning", intField("price_per_gb_month_sats")),
	rootCheck("systemd", "systemd.crash_loop", "root-only because systemd is outside daemon authority", stringField("unit")),
	rootCheck("systemd", "systemd.private_tmp", "root-only because unit inspection is outside daemon authority", stringField("unit")),
	rootCheck("systemd", "systemd.service_active", "root-only because systemd is outside daemon authority", stringField("unit")),
	check("version", "version.latest_release", "the release observer is configured", "warn on a failed release check or a newer release requiring manual action", stringField("version"), boolField("automatic"), timeField("eligible_at"),
		FieldSchema{Name: "advice", Type: FieldLogTemplate, Enum: []string{manualUpgradeAdvice}}),
	check("version", "version.running", "configuration is loaded", "ok for the compiled version", stringField("version")),
	nodePostDefinition(),
	watchSiteVersionDefinition(),
	watchSiteConfigDefinition(),
	check("wallet", "wallet.balance", "a wallet is configured", "warn at zero balance when storage is enabled or holds unexpired files, or when the SHIP/SLAP publication loop is configured to run", intField("satoshis"), intField("unconfirmed_satoshis"), intField("repair_outstanding"), intField("repair_terminal")),
	check("wallet", "wallet.funding", "a wallet is configured", "warn when spendable default-basket outputs are not indexed as fundable", intField("count"), intField("satoshis")),
	check("wallet", "wallet.outputs", "a wallet is configured", "ok when the output count is readable", intField("count")),
	check("wallet", "wallet.responding", "a wallet is configured", "warn when wallet state is unavailable"),
	check("whatsonchain", "whatsonchain.chain_info", "the chain-info observer is configured", "warn when the bounded chain-info probe fails"),
	check("x402", "x402.discovery", "at least one route quotes a positive price to a non-operator. Otherwise skipped as not configured", "OK when every such route is covered by a positive or varying price entry or matching template. Fail when any is missing", boolField("enabled"), boolField("present")),
}

// Manifest returns a defensive copy of the registry iterated by both report
// surfaces.
func Manifest() []Definition {
	result := make([]Definition, len(manifest))
	copy(result, manifest)
	for i := range result {
		result[i].Fields = append([]FieldSchema(nil), result[i].Fields...)
		for field := range result[i].Fields {
			result[i].Fields[field].Enum = append([]string(nil), result[i].Fields[field].Enum...)
		}
		result[i].ReasonCodes = append([]Code(nil), result[i].ReasonCodes...)
	}
	return result
}

func definition(id string) (Definition, bool) {
	if def, ok := sidecarDefinition(id); ok {
		return def, true
	}
	for _, item := range manifest {
		if item.ID == id {
			return item, true
		}
	}
	return Definition{}, false
}
