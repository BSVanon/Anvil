package topics

// IdentityLookupServiceName is the BRC-87 canonical name for the
// identity lookup service. Used by the canonical lookup at
// internal/overlay/lookups/identity.go and by the legacy compat shim.
const IdentityLookupServiceName = "ls_identity"

// IdentityLookupQuery is the client wire shape (types.ts:20-28).
// CertifierKey and Outpoint are Anvil extensions. A non-empty CertifierKey
// joins Certifiers. Send raw JSON to distinguish an absent field from null.
type IdentityLookupQuery struct {
	IdentityKey      string            `json:"identityKey,omitempty"`
	CertifierKey     string            `json:"certifierKey,omitempty"`
	Outpoint         string            `json:"outpoint,omitempty"`
	Attributes       map[string]string `json:"attributes,omitempty"`
	SerialNumber     string            `json:"serialNumber,omitempty"`
	Certifiers       []string          `json:"certifiers,omitempty"`
	CertificateTypes []string          `json:"certificateTypes,omitempty"`
	Limit            int64             `json:"limit,omitempty"`
	Offset           int64             `json:"offset,omitempty"`
}
