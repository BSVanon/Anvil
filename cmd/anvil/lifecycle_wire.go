package main

import (
	"fmt"
	"log"
	"os"
	"os/signal"
	"syscall"
)

func (rt *nodeRuntime) waitForShutdown() {
	// Block until signal
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGINT, syscall.SIGTERM)
	s := <-sig
	_, _ = fmt.Println()
	log.Printf("received %v, shutting down", s)
}
