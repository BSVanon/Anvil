package main

import "os"

const daemonRestartExitCode = 75

func main() {
	if dispatch(os.Args[1:]) {
		return
	}
	code := runNode()
	flushEngineLog()
	if code != 0 {
		os.Exit(code)
	}
}

func runNode() int {
	applyDaemonUmask() // before any store is opened
	rt := &nodeRuntime{}
	defer rt.close()
	rt.wireHeader()
	rt.wireStores()
	rt.wireServices()
	// The public index rebuild runs after synchronous overlay boot repair.
	rt.startMessageBoxIndex()
	rt.wireHeartbeat()
	rt.wireOps()
	if rt.waitForShutdown() {
		return daemonRestartExitCode
	}
	return 0
}

func (rt *nodeRuntime) wireServices() {
	rt.initSidecars()
	rt.wireOverlay()
	rt.wireWallet()
	rt.wireMesh()
	rt.wireAPI()
}

func tipIsStale(tipUnix, nowUnix int64, thresholdSecs int) bool {
	return nowUnix-tipUnix > int64(thresholdSecs)
}
