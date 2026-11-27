//go:build !unix

package main

// Non-Unix systems do not provide the directory fsync operation used here.
func syncPublishDirectory(string) error { return nil }
