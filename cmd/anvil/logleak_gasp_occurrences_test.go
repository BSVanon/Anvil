package main

import "github.com/BSVanon/Anvil/internal/testlog"

func init() {
	// The GASP page warning includes the outpoint twice in first_error and
	// three times in skipped_1. Those two attributes each include the error.
	outpoint := testlog.Known{
		Finding: testlog.Finding{Surface: "log", Kind: "dot outpoint"},
		Detail:  "GASP page warning repeats the skipped output",
		Owner:   "G2a",
	}
	upstream := testlog.Known{
		Finding: testlog.Finding{Surface: "log", Kind: "upstream"},
		Detail:  "GASP page warning repeats the item error text",
		Owner:   "G2a",
	}
	testlog.AddKnownOccurrences("TestLogLeakGT8GR2GASP/page", outpoint, outpoint, outpoint, outpoint, upstream)
}
