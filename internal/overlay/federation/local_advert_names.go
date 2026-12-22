package federation

import (
	"github.com/bsv-blockchain/go-overlay-discovery-services/pkg/types"
	"github.com/bsv-blockchain/go-sdk/overlay"
)

// VisitLocalAdvertNames reads names from discovery records without hydrating
// BEEF. Returning false from visit stops both scans.
func VisitLocalAdvertNames(ship *SHIPStorage, slap *SLAPStorage, domain, identity string, visit func(overlay.Protocol, string) bool) error {
	if domain == "" || identity == "" {
		return nil
	}
	more := true
	if err := ship.walkSHIP(func(record *types.SHIPRecord) bool {
		if record.Domain == domain && record.IdentityKey == identity {
			more = visit(overlay.ProtocolSHIP, record.Topic)
		}
		return more
	}); err != nil || !more {
		return err
	}
	return slap.walkSLAP(func(record *types.SLAPRecord) bool {
		return record.Domain != domain || record.IdentityKey != identity || visit(overlay.ProtocolSLAP, record.Service)
	})
}
