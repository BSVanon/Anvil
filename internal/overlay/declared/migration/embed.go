// Package migration embeds the declarations used by the v3.9.0 topic migration.
// The declarations are data only; boot does not load them from this package.
package migration

import "embed"

// FS contains the three exact declarations as migration-only data.
//
//go:embed *.json
var FS embed.FS
