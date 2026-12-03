package main

import (
	"fmt"
	"strings"
	"time"
)

type guidedSyncResult struct {
	synced bool
	height int
}

func showHeaderProgress(deps guidedDeps, statusURL, displayStatus string) guidedSyncResult {
	clearGuidedScreen(deps)
	total := guidedStepTotal(deps)
	fmt.Fprintf(deps.out, `

  ━━━ STEP %d of %d: Syncing Block Headers ━━━


  Your node is downloading BSV block headers (80 bytes each).
  This is NOT the full blockchain — just headers for SPV
  verification. Usually takes 1-3 minutes.


`, total, total)
	now := deps.now
	if now == nil {
		now = time.Now
	}
	deadline := now().Add(deps.maxWait)
	last, stable := 0, 0
	for remaining := deadline.Sub(now()); remaining > 0; remaining = deadline.Sub(now()) {
		height, err := deps.poll(statusURL, minDuration(3*time.Second, remaining))
		if err == nil && height > 0 {
			if height == last && height > 900000 {
				stable++
			} else {
				stable = 0
			}
			last = height
			approxTip := 942000
			if height > approxTip {
				approxTip = height
			}
			percent := height * 100 / approxTip
			filled := percent * 40 / 100
			bar := strings.Repeat("█", filled) + strings.Repeat("░", 40-filled)
			fmt.Fprintf(deps.out, "\r    %s  %3d%%  block %d  ", bar, percent, height)
			if stable >= 3 {
				fmt.Fprintf(deps.out, "\n\n    ✓ Synced to block %d — your node is at the chain tip.\n", height)
				return guidedSyncResult{synced: true, height: height}
			}
		} else {
			fmt.Fprint(deps.out, "\r    ⏳  Starting up...                                        ")
		}
		remaining = deadline.Sub(now())
		if remaining <= 0 {
			break
		}
		deps.sleep(minDuration(2*time.Second, remaining))
	}
	fmt.Fprintf(deps.out, "\n\n    ⏳ The 5-minute wait ran out. Still syncing (block %d). Running in background.\n", last)
	fmt.Fprintf(deps.out, "       Check: curl -s %s\n", displayStatus)
	return guidedSyncResult{height: last}
}

// guidedStepTotal is the number of numbered steps shown: four, or three when
// the funding step is skipped (gateway mode).
func guidedStepTotal(deps guidedDeps) int {
	if deps.stepTotal > 0 {
		return deps.stepTotal
	}
	return 4
}
