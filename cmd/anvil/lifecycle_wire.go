package main

import (
	"fmt"
	"log"
	"os"
	"os/signal"
	"syscall"
)

func (rt *nodeRuntime) waitForShutdown() bool {
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGINT, syscall.SIGTERM)
	defer signal.Stop(sig)
	select {
	case s := <-sig:
		_, _ = fmt.Println()
		log.Printf("received %v, shutting down", s)
		return false
	case <-rt.restartCh:
		log.Printf("operator requested restart, shutting down")
		return true
	}
}
