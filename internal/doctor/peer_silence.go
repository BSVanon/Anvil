package doctor

// PeerSilenceID is the optional row for the mesh peers an operator watches
// (ops.watch_peers). It is operator-only: it names identity keys the operator
// configured, so it never appears on a public route.
const PeerSilenceID = "mesh.peer_silence"

func peerSilenceDefinition() Definition {
	def := check("mesh", PeerSilenceID,
		"ops.watch_peers names at least one mesh peer",
		"ok when no watched peer is silent; warn while one or more has had no live mesh connection and no frame for longer than ops.peer_silence_after; absent when ops.watch_peers names no peer other than this node; skipped as not_applicable when it does but the node runs no mesh",
		intField("watched"), intField("silent"),
		FieldSchema{Name: "silent_peers", Type: FieldStringArray})
	def.Optional = true
	return def
}
