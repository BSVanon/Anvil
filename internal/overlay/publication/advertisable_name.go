package publication

import (
	"strings"

	"github.com/bsv-blockchain/go-overlay-discovery-services/pkg/utils"
	"github.com/bsv-blockchain/go-sdk/overlay"
)

// AdvertisableName uses the naming rule enforced by SHIP/SLAP admission in
// go-overlay-discovery-services v0.3.4 (pkg/shared/admittance.go).
func AdvertisableName(protocol overlay.Protocol, name string) bool {
	return ((protocol == overlay.ProtocolSHIP && strings.HasPrefix(name, "tm_")) ||
		(protocol == overlay.ProtocolSLAP && strings.HasPrefix(name, "ls_"))) &&
		utils.IsValidTopicOrServiceName(name)
}
