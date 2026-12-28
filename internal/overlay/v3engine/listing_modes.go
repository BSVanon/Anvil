package v3engine

import (
	"github.com/BSVanon/Anvil/internal/overlay/declared"
	"github.com/bsv-blockchain/go-sdk/overlay"
)

type listingModes map[string]declared.Mode

// SetDeclaredModes snapshots the modes of the hosted declarations before the
// handlers start serving requests.
func (h *Handlers) SetDeclaredModes(loaded []declared.Loaded) {
	h.declaredModes = make(listingModes)
	for _, item := range loaded {
		if mode := item.Decl.Mode; mode != "" {
			h.declaredModes[item.Decl.Manager] = mode
			h.declaredModes[item.Decl.Service] = mode
		}
	}
}

func (m listingModes) withMetadata(metadata map[string]*overlay.MetaData) any {
	if len(m) == 0 {
		return metadata
	}
	listing := make(map[string]any, len(metadata))
	for name, item := range metadata {
		if mode := m[name]; mode != "" {
			listing[name] = struct {
				*overlay.MetaData
				Mode declared.Mode `json:"mode"`
			}{MetaData: item, Mode: mode}
		} else {
			listing[name] = item
		}
	}
	return listing
}
