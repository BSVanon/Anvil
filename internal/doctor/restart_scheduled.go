package doctor

// RestartScheduledID is the optional row that says when the node will restart
// itself to apply saved settings. It exists only while that restart is due.
const RestartScheduledID = "config.restart_scheduled"

func restartScheduledDefinition() Definition {
	def := check("config", RestartScheduledID,
		"node.settings_restart_hour is set and saved settings wait for a restart",
		"ok with the time of the next self-restart (RFC 3339, UTC); absent when the hour is unset or nothing waits",
		timeField("due_at"))
	def.Optional = true
	return def
}
