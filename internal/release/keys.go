package release

// trustedPublicKeyHex is filled with offline release-signing public keys when
// a release is cut. An empty list deliberately trusts nobody.
var trustedPublicKeyHex = []string{}
