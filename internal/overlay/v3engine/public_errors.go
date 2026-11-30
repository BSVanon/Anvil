package v3engine

import (
	"log/slog"
	"net/http"

	"github.com/BSVanon/Anvil/internal/overlay/health"
)

func logPublicError(status int, err error) {
	if health.IsLoggedLookupError(err) {
		return
	}
	if status >= http.StatusInternalServerError {
		slog.Warn("overlay request failed", "status", status, "error", err)
		return
	}
	slog.Debug("overlay request refused", "status", status, "error", err)
}

func writePublicError(w http.ResponseWriter, status int, message string, err error) {
	logPublicError(status, err)
	writeError(w, status, message)
}
