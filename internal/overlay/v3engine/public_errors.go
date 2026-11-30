package v3engine

import (
	"log/slog"
	"net/http"

	"github.com/BSVanon/Anvil/internal/publicerr"
)

func logPublicError(status int, err error) {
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

func publicErrorMessage(err error, fallback string) string {
	return publicerr.Message(err, fallback)
}
