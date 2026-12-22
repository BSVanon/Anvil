package sidecar

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
)

// The registry persists the creation and edit nonces without exposing them
// through the admin API. The revision also covers the decoded configuration,
// so a manual edit invalidates quotes even when it leaves both nonces intact.
type registryEntry struct {
	entryJSON
	Instance        string `json:"instance,omitempty"`
	Edit            string `json:"edit,omitempty"`
	CredentialBound bool   `json:"credential_bound,omitempty"`
}

func (e *registryEntry) UnmarshalJSON(data []byte) error {
	type plain registryEntry
	e.entryJSON = entryJSON(DefaultEntry("", ""))
	return decodeEntry(data, (*plain)(e))
}

func toRegistryEntry(e Entry) registryEntry {
	return registryEntry{entryJSON: entryJSON(e), Instance: e.instance, Edit: e.edit, CredentialBound: e.credentialBound}
}

func (e registryEntry) entry() Entry {
	entry := Entry(e.entryJSON)
	entry.instance, entry.edit = e.Instance, e.Edit
	entry.credentialBound = e.CredentialBound
	// The decoded entry can contain only JSON-representable values.
	data, _ := json.Marshal(e)
	digest := sha256.Sum256(data)
	entry.revision = hex.EncodeToString(digest[:])
	return entry
}

func encodeEntries(entries []Entry) ([]byte, error) {
	return encodeSidecarJSON(storedEntries(entries))
}

func storedEntries(entries []Entry) []registryEntry {
	top := make([]registryEntry, len(entries))
	for i, entry := range entries {
		top[i] = toRegistryEntry(entry)
	}
	return top
}

func writeEntries(path string, entries []Entry) error {
	data, err := encodeEntries(entries)
	if err != nil {
		return err
	}
	return writeSidecarJSON(path, data)
}
