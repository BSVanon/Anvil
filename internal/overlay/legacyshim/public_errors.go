package legacyshim

import (
	"log/slog"
	"net/http"

	"github.com/BSVanon/Anvil/internal/publicerr"
)

func logLegacyPublicError(status int, err error) {
	if status >= http.StatusInternalServerError {
		slog.Warn("legacy overlay request failed", "status", status, "error", err)
		return
	}
	slog.Debug("legacy overlay request refused", "status", status, "error", err)
}

func writeLegacyPublicError(w http.ResponseWriter, status int, message string, err error) {
	logLegacyPublicError(status, err)
	writeLegacyError(w, status, message)
}

func legacyPublicErrorMessage(err error, fallback string) string {
	return publicerr.Message(err, fallback)
}
