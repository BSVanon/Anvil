//go:build !unix

package main

type dataDirReport struct {
	Changed         []string
	Failed          []string
	RootForeign     bool
	ForeignChildren int
}

// privateDataDirs is a no-op where the platform has no owner and mode bits.
func privateDataDirs(string, int, bool, uint32) (dataDirReport, error) { return dataDirReport{}, nil }
