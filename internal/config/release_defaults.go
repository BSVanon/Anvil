package config

const (
	// DefaultMeshSeed is the release bootstrap peer for new installations.
	DefaultMeshSeed = "wss://anvil.sendbsv.com/mesh"
	// DefaultHeaderFallbackPeer is the release peer used when header P2P sync is unavailable.
	DefaultHeaderFallbackPeer = "https://anvil.sendbsv.com"
	// DefaultExplorerOrigin is the release fallback origin for the explorer route.
	DefaultExplorerOrigin = "ce15872085966376ffe4479ecf32d88fc6be026aed0246054bf7bfaab2ea756a_0"
	// DefaultSecondaryARCURL is the endpoint used by the legacy secondary ARC
	// settings when no explicit URL is given.
	DefaultSecondaryARCURL = "https://arc.taal.com"
	// DefaultReleaseDiscoveryAddress is the mainnet P2PKH address of the first
	// compiled release-signing key. Published manifest transactions mark this
	// address so a node can discover signed releases without a hosted index.
	DefaultReleaseDiscoveryAddress = "19NDXHQTLft4rvwqEQ3jv4Bi8NVrXGxct"
)
