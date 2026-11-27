package txrelay

import "fmt"

// ARCHTTPError is an ARC answer whose HTTP status is neither 200 nor 201. ARC
// answers a transaction it refuses with the refusal's own code as the status
// (460 to 475 for a transaction it judges invalid, pkg/api/status.go), so a
// caller can tell a refused transaction from a failed request. Its text is
// the text Submit has always returned for such an answer.
type ARCHTTPError struct {
	StatusCode int
	Body       string
}

func (e *ARCHTTPError) Error() string {
	return fmt.Sprintf("ARC returned %d: %s", e.StatusCode, e.Body)
}

// Refused reports whether the HTTP status is ARC's conclusive refusal of the
// transaction bytes. These codes cover invalid unlocking scripts (461),
// missing or spent inputs (462), malformed transactions (463), invalid
// outputs (464), insufficient fees (465), conflicts (466), frozen inputs
// (471 and 472), cumulative fees (473), and transaction size (474). Form and
// request errors such as 460 and 476 are deliberately not refusals.
func (e *ARCHTTPError) Refused() bool {
	if e == nil {
		return false
	}
	switch e.StatusCode {
	case 461, 462, 463, 464, 465, 466, 471, 472, 473, 474:
		return true
	default:
		return false
	}
}
