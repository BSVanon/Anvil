package testlog

import (
	"fmt"
	"strings"
)

type RouteClass string

const (
	NoInput  RouteClass = "no_input"
	Local    RouteClass = "local"
	Upstream RouteClass = "upstream"
)

// CheckRouteClass keeps an absent class or missing upstream coverage from
// silently falling back to an admission-only probe.
func CheckRouteClass(pattern string, class RouteClass, localStore string, countedSuccess bool) error {
	switch class {
	case NoInput:
		// {$} is the ServeMux end anchor and binds no value.
		path := strings.ReplaceAll(pattern, "{$}", "")
		if strings.Contains(path, "{") || (strings.HasSuffix(path, "/") && !strings.HasSuffix(pattern, "{$}")) {
			return fmt.Errorf("%s: no_input route binds a wildcard", pattern)
		}
	case Local:
		if strings.TrimSpace(localStore) == "" {
			return fmt.Errorf("%s: local route must name its store", pattern)
		}
	case Upstream:
		if !countedSuccess {
			return fmt.Errorf("%s: upstream route lacks a counted success probe", pattern)
		}
	default:
		return fmt.Errorf("%s: missing or invalid route class %q", pattern, class)
	}
	return nil
}
