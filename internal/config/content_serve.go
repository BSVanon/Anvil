package config

import (
	"fmt"
	"log"
	"strings"
)

// The [content] serve values.
const (
	ContentServeAll    = "all"
	ContentServeScoped = "scoped"
	ContentServeOff    = "off"
)

// finalizeContentServe defaults serve to "all", refuses any other value
// than the three, and normalizes allow_origins as track_origins is. A list
// set while serve is not "scoped" does nothing, so it is logged.
func finalizeContentServe(c *ContentConfig) error {
	switch c.Serve {
	case "":
		c.Serve = ContentServeAll
	case ContentServeAll, ContentServeScoped, ContentServeOff:
	default:
		return fmt.Errorf(`invalid [content] serve %q: must be "all", "scoped" or "off"`, c.Serve)
	}
	for i, o := range c.AllowOrigins {
		n, ok := normalizeOutpoint(strings.TrimSpace(o))
		if !ok {
			return fmt.Errorf(`invalid [content] allow_origins entry %q: want "txid_vout" or "txid.vout"`, o)
		}
		c.AllowOrigins[i] = n
	}
	if len(c.AllowOrigins) > 0 && c.Serve != ContentServeScoped {
		log.Printf("content: allow_origins is set but serve is %q; the list is used only when serve = %q", c.Serve, ContentServeScoped)
	}
	return nil
}
