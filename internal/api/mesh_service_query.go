package api

import (
	"net/url"

	"github.com/BSVanon/Anvil/internal/sidecar"
)

func meshServiceQuery(raw string) (name string, include, valid bool) {
	if len(raw) > 1024 {
		return "", false, false
	}
	values, err := url.ParseQuery(raw)
	if err != nil {
		return "", false, false
	}
	if services, supplied := values["service"]; supplied {
		if len(services) != 1 || !sidecar.ValidName(services[0]) {
			return "", false, false
		}
		name, include = services[0], true
	}
	if includes, supplied := values["include"]; supplied {
		if len(includes) != 1 || includes[0] != "services" {
			return "", false, false
		}
		include = true
	}
	return name, include, true
}
