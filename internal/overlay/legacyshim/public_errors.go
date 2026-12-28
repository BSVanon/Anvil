package legacyshim

import (
	"log/slog"
	"net/http"

	"github.com/BSVanon/Anvil/internal/netguard"
	"github.com/BSVanon/Anvil/internal/overlay/health"
)

func logLegacyPublicError(status int, err error) {
	if health.IsLoggedLookupError(err) {
		return
	}
	if status >= http.StatusInternalServerError {
		slog.Warn("legacy overlay request failed", "status", status, "error_class", netguard.ErrorClass(err))
		return
	}
	slog.Debug("legacy overlay request refused", "status", status, "error_class", netguard.ErrorClass(err))
}

func writeLegacyPublicError(w http.ResponseWriter, status int, message string, err error) {
	logLegacyPublicError(status, err)
	writeLegacyError(w, status, message)
}
