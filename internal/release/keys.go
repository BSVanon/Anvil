package release

// trustedPublicKeyHex is filled with keys from anvil release wallet-key or
// anvil release keygen when a release is cut. An empty list trusts nobody.
var trustedPublicKeyHex = []string{
	// Maintainer release-signing key, held in BSV Desktop (anvil release wallet-key, 2026-11-29).
	"03d75f65bc4ddcf6aacc18f1e84b24b83da7d4fae5b72f1d099343e5212af23ebe",
}
