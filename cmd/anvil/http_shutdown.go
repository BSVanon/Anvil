package main

import (
	"context"
	"net/http"
	"time"
)

const httpShutdownTimeout = 10 * time.Second

func (rt *nodeRuntime) registerHTTPServer(server *http.Server) {
	if server == nil {
		return
	}
	rt.httpServersMu.Lock()
	rt.httpServers = append(rt.httpServers, server)
	rt.httpServersMu.Unlock()
}

func (rt *nodeRuntime) shutdownHTTPServers() {
	rt.httpServersMu.Lock()
	servers := append([]*http.Server(nil), rt.httpServers...)
	rt.httpServers = nil
	rt.httpServersMu.Unlock()
	for _, server := range servers {
		ctx, cancel := context.WithTimeout(context.Background(), httpShutdownTimeout)
		err := server.Shutdown(ctx)
		cancel()
		if err != nil {
			_ = server.Close()
		}
	}
}
