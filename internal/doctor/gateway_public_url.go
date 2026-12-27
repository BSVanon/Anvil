package doctor

// gatewayPublicURL is the gateway.public_url row. published_by names every
// path that publishes node.public_url beyond this node's own answers
// (Inputs.PublicURLPublishers); the row warns only when the caller found
// some of them unchosen on a node meant to be closed
// (Inputs.PublicURLUnchosen), and names those in not_chosen. Both lists are
// decided by the caller from the configuration. present says whether a URL
// is configured at all.
func gatewayPublicURL(inputs Inputs) Result {
	fields := map[string]any{"present": inputs.PublicURLPresent}
	if !inputs.PublicURLPresent {
		return Result{ID: "gateway.public_url", Status: StatusOK, Fields: fields}
	}
	if len(inputs.PublicURLPublishers) > 0 {
		fields["published_by"] = append([]string(nil), inputs.PublicURLPublishers...)
	}
	if len(inputs.PublicURLUnchosen) == 0 {
		return Result{ID: "gateway.public_url", Status: StatusOK, Fields: fields}
	}
	fields["not_chosen"] = append([]string(nil), inputs.PublicURLUnchosen...)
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
		return "gateway public URL is published by paths this closed gateway did not choose"
	case status == StatusOK && fields["published_by"] != nil:
		return "gateway public URL is published as this node's configuration chooses"
	case status == StatusOK && fields["present"] == true:
		return "gateway public URL is used only in this node's own answers"
	case status == StatusOK:
		return "gateway public URL is absent"
	}
	return summary
}
