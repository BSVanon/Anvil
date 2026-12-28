package doctor

const GatewaySiteConfigID = "gateway.site_config"

func gatewaySiteConfigDefinition() Definition {
	def := check("gateway", GatewaySiteConfigID, "site config is on",
		"warn for observed site config or inventory issues", hostField("host"),
		enumField("code", "too_large", "invalid_json", "duplicate_key", "unknown_version",
			"fallback_invalid", "fallback_file_missing", "fallback_duplicate", "fallback_limit",
			"header_unknown", "header_duplicate", "header_invalid",
			"existing_not_enabled", "inventory_reset", "inventory_unwritten"),
		intField("count"))
	def.Optional = true
	return def
}
