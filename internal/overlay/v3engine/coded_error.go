package v3engine

import "net/http"

// codedError matches the operator API's stable refusal shape for an explicit,
// retry-after-capacity condition on a public overlay route.
type codedError struct {
	Status      string `json:"status"`
	Code        string `json:"code"`
	Description string `json:"description"`
	Error       string `json:"error"`
}

func writeCodedError(w http.ResponseWriter, status int, code, description string) {
	writeJSON(w, status, codedError{Status: "error", Code: code, Description: description, Error: description})
}
