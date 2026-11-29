//go:build unix

package main

import "github.com/BSVanon/Anvil/internal/fsutil"

func syncPublishDirectory(path string) error { return fsutil.SyncDir(path) }
