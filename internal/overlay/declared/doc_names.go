package declared

// BRC-87 Master Rules allow lowercase letters, digits and single separating underscores. Use
// tm_ for a manager and ls_ for a service. Anvil limits both names to 235 bytes total to fit
// the declaration file and its atomic-write temporary filename. A declaration has no path,
// contact host, key, or storage-prefix capability.
//
// The optional mode member is exactly "strict" or "federated". A present null or empty string
// is refused with bad_mode. The member records the author's terminology from BRC-183
// (Using the Terms). Anvil defines the JSON member and leaves conformance to the author.
