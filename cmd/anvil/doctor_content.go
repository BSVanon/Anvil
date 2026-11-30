package main

// doctorContentChecks reports [content] serve's state from the /status
// response cmdDoctor already fetched (statusResp, from doctorStatusProbe):
// the mode, a scoped node's index progress, and anything that needs an
// operator's look — an origin refused at a cap, or a scan that could not
// fetch everything. It makes no network call of its own and changes no
// field: internal/content/serve_gate.go's ServeStatus already carries every
// value read here (nil, so no "content" field at all, under "all"; "serve"
// and "refused" only under "off"; every IndexStatus field too under
// "scoped"). It never fails the run: a refused origin or an incomplete scan
// is surfaced so an operator notices, but the index retries an incomplete
// scan on its own, and a refused origin is retried once one is dropped or
// it gets a new version (see docs/operator/content-serving.md), the same
// way an unissued certificate is a warning here, not a failure.
func doctorContentChecks(statusResp map[string]interface{}, apiAvailable, hasTxFolder bool) int {
	if !apiAvailable {
		skip("content serving: API not answering")
		return 0
	}
	content, ok := statusResp["content"].(map[string]interface{})
	if !ok {
		pass("content serving: all (default) — every /content request answered")
		return 0
	}
	serve, _ := content["serve"].(string)
	refused, _ := content["refused"].(float64)
	if serve != "scoped" {
		pass("content serving: %s — %d request(s) refused", serve, int(refused))
		return 0
	}

	index, _ := content["index"].(string)
	origins, _ := content["origins"].(float64)
	scanned, _ := content["origins_scanned"].(float64)
	incomplete, _ := content["origins_incomplete"].(float64)
	capRefused, _ := content["origins_refused"].(float64)
	outpoints, _ := content["outpoints"].(float64)
	outpointsCap, _ := content["outpoints_cap"].(float64)

	pass("content serving: scoped, index %s — %d/%d origin(s) scanned, %d outpoint(s) (cap %d), %d request(s) refused",
		index, int(scanned), int(origins), int(outpoints), int(outpointsCap), int(refused))
	if origins == 0 && !hasTxFolder {
		warn("scoped with nothing in scope: /content serves nothing")
	}
	if incomplete > 0 {
		warn("content index: %d origin(s) could not be fully scanned (fetch error or timeout) — retried automatically", int(incomplete))
	}
	if capRefused > 0 {
		warn("content index: %d origin(s) refused at a cap — their plain /content form serves nothing of them until one is dropped or a cap is raised", int(capRefused))
	}
	return 0
}
