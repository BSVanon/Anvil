package config

import (
	"fmt"
	"os"
	"sort"
	"strings"

	"github.com/BurntSushi/toml"
)

// The [content] serve values.
const (
	ContentServeAll    = "all"
	ContentServeScoped = "scoped"
	ContentServeOff    = "off"
)

// finalizeContentServe defaults serve to "all", refuses any other value
// than the three, and normalizes allow_origins as track_origins is. A list
// set while serve is not "scoped" does nothing, so it is recorded as a warning.
func finalizeContentServe(cfg *Config) error {
	c := &cfg.Content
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
		cfg.addWarning(fmt.Sprintf("content: allow_origins is set but serve is %q; the list is used only when serve = %q", c.Serve, ContentServeScoped))
	}
	return nil
}

// undecodedContentKeys is md's undecoded keys (TOML recognized them, but no
// Config field claimed them) whose first segment is "content", dotted and
// sorted. A key under any other table, such a misspelled field elsewhere, is
// not this function's concern. Load calls this directly; UnknownContentKeys
// is the same check for a caller (doctor) with only a path, not a MetaData.
func undecodedContentKeys(md toml.MetaData) []string {
	var keys []string
	for _, k := range md.Undecoded() {
		if len(k) > 0 && k[0] == "content" {
			keys = append(keys, k.String())
		}
	}
	sort.Strings(keys)
	return keys
}

// UnknownContentKeys re-reads path and reports any [content] key the TOML
// decoder saw that ContentConfig has no field for — most often a misspelled
// serve. It does its own decode into a throwaway Config, independent of
// Load's defaulting and finalization, so it has no effect on what Load
// returns. A path that fails to read or parse reports no keys: Load already
// refuses that config with its own error.
func UnknownContentKeys(path string) []string {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	var cfg Config
	md, err := toml.Decode(string(data), &cfg)
	if err != nil {
		return nil
	}
	return undecodedContentKeys(md)
}
