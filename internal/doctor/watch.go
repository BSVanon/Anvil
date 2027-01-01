package doctor

const (
	WatchSiteVersionID = "watch.site_version"
	WatchSiteConfigID  = "watch.site_config"
	WatchSiteBytesID   = "watch.site_bytes"
)

func watchSiteConfigDefinition() Definition {
	def := check("watch", WatchSiteConfigID, "a watched site has an origin",
		"report invalid maps and dropped headers, config issues, or an unavailable observation",
		hostField("host"), enumField("code", "none", "config_issue", "config_dropped", "header_dropped",
			"not_observed", "not_tracked", "map_invalid"), intField("seq"), stringField("alert_key"), intField("alert_epoch"))
	def.Optional = true
	return def
}

func WatchSiteConfig(host string, code Code, epoch uint64, seq int) Result {
	status, reason, summary := StatusOK, Code(""), "site config is healthy"
	switch code {
	case "header_dropped", "map_invalid":
		status, summary = StatusFail, "site config check failed"
	case "config_issue", "config_dropped":
		status, summary = StatusWarn, "site config needs attention"
	case "not_tracked", "not_observed":
		status, reason, summary = StatusSkipped, CodeUnavailable, "site config is unavailable"
	}
	return Result{ID: WatchSiteConfigID, Status: status, Code: reason, Summary: summary, Fields: map[string]any{
		"host": host, "code": string(code), "seq": seq, "alert_key": AlertKey("site", host), "alert_epoch": epoch,
	}}
}

func watchSiteVersionDefinition() Definition {
	def := check("watch", WatchSiteVersionID, "a watched site has an origin",
		"warn on a new version or reset, and skip a settled site when the tracker is unavailable",
		hostField("host"), enumField("state", "baseline", "acked", "new_version", "expired", "reset", "unavailable"),
		intField("unacked"), intField("alert_epoch"), stringField("alert_key"), boolField("pending"))
	def.Optional = true
	def.ReasonCodes = append(def.ReasonCodes, "not_tracked", "tracker_error", "alert_undelivered",
		"state_unwritten", "delivery_unwritten", "state_unsure")
	return def
}

func watchUnavailableCode(code Code) bool {
	return code == "not_tracked" || code == "tracker_error"
}

func WatchSiteVersion(host, state, key string, epoch uint64, unacked int, pending bool, code Code) Result {
	status, summary := StatusOK, "site version is settled"
	switch {
	case state == "unavailable":
		status, summary = StatusSkipped, "site version is unavailable"
		if !watchUnavailableCode(code) {
			code = "tracker_error"
		}
	case state == "new_version" || state == "reset":
		status, summary = StatusWarn, "site version awaits acknowledgement"
	}
	fields := map[string]any{"host": host, "state": state, "unacked": unacked, "alert_epoch": epoch,
		"alert_key": key, "pending": pending}
	return Result{ID: WatchSiteVersionID, Status: status, Summary: summary, Fields: fields, Code: code}
}
