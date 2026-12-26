package doctor

// gatewayPublicURL is the gateway.public_url row: it warns, naming them,
// when any path publishes node.public_url beyond this node's own answers
// (Inputs.PublicURLPublishers, decided by the caller from the configuration),
// and passes otherwise. present says whether a URL is configured at all.
func gatewayPublicURL(inputs Inputs) Result {
	fields := map[string]any{"present": inputs.PublicURLPresent}
	if !inputs.PublicURLPresent || len(inputs.PublicURLPublishers) == 0 {
		return Result{ID: "gateway.public_url", Status: StatusOK, Fields: fields}
	}
	fields["published_by"] = append([]string(nil), inputs.PublicURLPublishers...)
	return Result{ID: "gateway.public_url", Status: StatusWarn, Fields: fields}
}

// gatewayPublicURLSummary is the plain-words summary of a gateway.public_url
// row; any other row keeps its summary.
func gatewayPublicURLSummary(id string, status Status, fields map[string]any, summary string) string {
	if id != "gateway.public_url" {
		return summary
	}
	switch {
	case status == StatusWarn:
		return "gateway public URL is published beyond this node's own answers"
	case status == StatusOK && fields["present"] == true:
		return "gateway public URL is used only in this node's own answers"
	case status == StatusOK:
		return "gateway public URL is absent"
	}
	return summary
}
