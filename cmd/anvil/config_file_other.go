//go:build !unix

package main

import (
	"io/fs"
	"os"
)

func fileGroupID(fs.FileInfo) int { return -1 }

func openNoFollow(path string) (*os.File, error) { return os.Open(path) }
