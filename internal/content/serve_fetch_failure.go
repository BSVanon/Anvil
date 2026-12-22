package content

import "net/http"

func writeFetchFailure(w http.ResponseWriter, policy *servePolicy, message string) {
	if policy != nil && policy.mode == ServeScoped {
		// Doctor reports this count. Both kinds of neutral 404 increment it.
		policy.refusePlain(w)
		return
	}
	http.Error(w, message, http.StatusBadGateway)
}
