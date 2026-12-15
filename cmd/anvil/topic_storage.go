package main

import (
	"fmt"

	"github.com/BSVanon/Anvil/internal/config"
	"github.com/BSVanon/Anvil/internal/overlay/declared/operations"
)

// topicListJSON is the `anvil topic list --json` document. Storage appears only
// when the running node answered the operator route.
type topicListJSON struct {
	operations.State
	Storage []interface{} `json:"storage,omitempty"`
}

// topicStorageFromNode asks the running node's operator-only topic route for
// each declared topic's stored outputs, BEEF bytes and quota. It returns nil
// when the node does not answer, so the offline listing is unchanged.
func topicStorageFromNode(cfg *config.Config) []interface{} {
	endpoint := fmt.Sprintf("http://127.0.0.1%s/admin/topics", normalizePort(cfg.Node.APIListen))
	response := httpGetAuth(endpoint, cfg.API.AuthToken)
	storage, _ := response["storage"].([]interface{})
	return storage
}

// topicStorageSuffix renders one topic's stored size for the text listing.
func topicStorageSuffix(storage []interface{}, manager string) string {
	for _, raw := range storage {
		item, _ := raw.(map[string]interface{})
		if name, _ := item["topic"].(string); name != manager {
			continue
		}
		indexRefusals, _ := item["index_quota_refusals"].(float64)
		storedRefusals, _ := item["stored_bytes_refusals"].(float64)
		if counted, _ := item["counted"].(bool); !counted {
			return fmt.Sprintf(" storage=not-counted index_quota_refusals=%.0f stored_bytes_refusals=%.0f", indexRefusals, storedRefusals)
		}
		return fmt.Sprintf(" outputs=%.0f bytes=%.0f quota=%.0f index_quota_refusals=%.0f stored_bytes_refusals=%.0f", item["outputs"], item["bytes"], item["quota_bytes"], indexRefusals, storedRefusals)
	}
	return ""
}
