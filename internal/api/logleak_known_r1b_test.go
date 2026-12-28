package api

func init() {
	for _, suffix := range []string{"/legacy", "/legacy/inner"} {
		content := "GT-3/GET /content/{origin}/GET" + suffix
		logLeakKnown[content] = append(logLeakKnown[content], knownLogLeak("txid", "legacy content fetch failure", "G2a"))
	}
	for _, pattern := range []string{"POST /admin/sidecars", "PUT /admin/sidecars/{name}"} {
		id := "GT-7/" + pattern
		failure := id + "/helper error"
		logLeakKnown[failure] = append(logLeakKnown[failure],
			knownLogLeak("upstream", "sidecar health failure logs the configured upstream URL", "G2a"),
			knownLogLeak("form", "sidecar health failure logs the configured name", "G2a"))
	}
}
