package config

import "github.com/BSVanon/Anvil/internal/chainnet"

const (
	// DefaultMeshSeed is the release bootstrap peer for new installations.
	DefaultMeshSeed = "wss://anvil.sendbsv.com/mesh"
	// DefaultHeaderFallbackPeer is the release peer used when header P2P sync is unavailable.
	DefaultHeaderFallbackPeer = "https://anvil.sendbsv.com"
	// DefaultExplorerOrigin is the release fallback origin for the explorer route.
	DefaultExplorerOrigin = "e65aaf42dfc5b8d93a037cb6be5bd9ffaef11bac3f6f775c7d0286708a4cd9e1_0"
	// DefaultExplorerPublisher signs the explorer's catalog listings.
	DefaultExplorerPublisher = "0208ee4491ff6a1049dcd093de7b96eb91b1c96d756d3d5070f1639d92724c8cb2"
	// ExplorerCatalogName is the reserved catalog name for the explorer route.
	ExplorerCatalogName = "Anvil Explorer"
	// DefaultSecondaryARCURL is the endpoint used by the legacy secondary ARC
	// settings when no explicit URL is given.
	DefaultSecondaryARCURL = "https://arc.taal.com"
	// DefaultReleaseDiscoveryAddress is the mainnet P2PKH address of the first
	// compiled release-signing key. Published manifest transactions mark this
	// address so a node can discover signed releases without a hosted index.
	DefaultReleaseDiscoveryAddress = "19NDXHQTLft4rvwqEQ3jv4Bi8NVrXGxct"
)

// PreviousExplorerOrigins are release defaults written explicitly by earlier installers.
var PreviousExplorerOrigins = [...]string{
	"ce15872085966376ffe4479ecf32d88fc6be026aed0246054bf7bfaab2ea756a_0",
}

// ReleaseDefaults are the release bootstrap values for one network.
type ReleaseDefaults struct {
	MeshSeed           string
	HeaderFallbackPeer string
	ExplorerOrigin     string
	ExplorerPublisher  string
	SecondaryARCURL    string
	DiscoveryAddress   string
}

// ReleaseDefaultsFor returns the release defaults of network n: the
// constants above on mainnet, and none on testnet, where the operator names
// their own peers, explorer and release discovery address.
func ReleaseDefaultsFor(n chainnet.Network) ReleaseDefaults {
	if n == chainnet.Testnet {
		return ReleaseDefaults{}
	}
	return ReleaseDefaults{
		MeshSeed:           DefaultMeshSeed,
		HeaderFallbackPeer: DefaultHeaderFallbackPeer,
		ExplorerOrigin:     DefaultExplorerOrigin,
		ExplorerPublisher:  DefaultExplorerPublisher,
		SecondaryARCURL:    DefaultSecondaryARCURL,
		DiscoveryAddress:   DefaultReleaseDiscoveryAddress,
	}
}
