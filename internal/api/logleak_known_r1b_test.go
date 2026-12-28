package api

func init() {
	for _, suffix := range []string{"/legacy", "/legacy/inner"} {
		app := "GT-3/GET /app/{name}/GET" + suffix
		reply := knownAnvilReply("path", "app catalog miss echoes the requested name")
		reply.Finding.Surface = "body"
		logLeakKnown[app] = append(logLeakKnown[app], reply)

		content := "GT-3/GET /content/{origin}/GET" + suffix
		logLeakKnown[content] = append(logLeakKnown[content], knownLogLeak("txid", "legacy content fetch failure", "G2a"))
	}
	for _, pattern := range []string{"POST /admin/sidecars", "PUT /admin/sidecars/{name}"} {
		id := "GT-7/" + pattern
		failure := id + "/helper error"
		logLeakKnown[failure] = append(logLeakKnown[failure],
			knownLogLeak("upstream", "sidecar health failure logs the configured upstream URL", "G2a"),
			knownLogLeak("form", "sidecar health failure logs the configured name", "G2a"))
		for _, variant := range []string{"/success", "/helper error"} {
			reply := knownAnvilReply("form", "sidecar write echoes the configured name")
			reply.Finding.Surface = "body"
			logLeakKnown[id+variant] = append(logLeakKnown[id+variant], reply)
		}
	}
	for _, suffix := range []string{"", "/inner"} {
		id := "GT-6/GET /headers/range/range exceeds tip" + suffix
		for _, field := range []string{"from", "count"} {
			reply := knownAnvilReply(field, "headers range refusal echoes the requested "+field)
			reply.Finding.Surface = "body"
			logLeakKnown[id] = append(logLeakKnown[id], reply)
		}
	}
}
