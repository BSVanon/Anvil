package release

// trustedPublicKeyHex is filled with keys from anvil release wallet-key or
// anvil release keygen when a release is cut. An empty list trusts nobody.
var trustedPublicKeyHex = []string{}
