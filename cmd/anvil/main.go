package main

import "os"

func main() {
	if dispatch(os.Args[1:]) {
		return
	}
	runNode()
}

func runNode() {
	rt := &nodeRuntime{}
	defer rt.close()
	rt.wireHeader()
	rt.wireStores()
	rt.wireOverlay()
	rt.wireWallet()
	rt.wireMesh()
	rt.wireAPI()
	rt.waitForShutdown()
}

func tipIsStale(tipUnix, nowUnix int64, thresholdSecs int) bool {
	return nowUnix-tipUnix > int64(thresholdSecs)
}
