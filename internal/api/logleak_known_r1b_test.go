package api

func init() {
	for _, pattern := range []string{"POST /admin/sidecars", "PUT /admin/sidecars/{name}"} {
		id := "GT-7/" + pattern
		failure := id + "/helper error"
		logLeakKnown[failure] = append(logLeakKnown[failure],
			knownLogLeak("upstream", "sidecar health failure logs the configured upstream URL", "G2a"),
			knownLogLeak("form", "sidecar health failure logs the configured name", "G2a"))
	}
}
