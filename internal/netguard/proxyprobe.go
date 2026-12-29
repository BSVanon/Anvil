package netguard

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"time"

	"github.com/BSVanon/Anvil/internal/errclass"
	"github.com/BSVanon/Anvil/internal/netguard/proxyconf"
)

// ErrProxyNotAnswering is wrapped by ProbeProxy when the proxy does not
// accept a connection or does not answer a SOCKS5 greeting with "no
// authentication required".
var ErrProxyNotAnswering = errclass.ErrProxyNotAnswering

// ProbeProxy checks that the proxy in a net.proxy URL answers: it connects
// and sends a SOCKS5 greeting offering no authentication, and wants the
// method accepted. It asks the proxy to connect nowhere. An empty URL is
// an error.
func ProbeProxy(ctx context.Context, proxyURL string, timeout time.Duration) error {
	addr, err := proxyconf.ParseProxy(proxyURL)
	if err != nil {
		return err
	}
	if addr == "" {
		return errors.New("netguard: net.proxy is not set")
	}
	if timeout <= 0 {
		timeout = 5 * time.Second
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	// Errors below name a stage and a class, never the proxy's address.
	conn, err := (&net.Dialer{}).DialContext(ctx, "tcp", addr)
	if err != nil {
		return fmt.Errorf("%w: connecting: %s", ErrProxyNotAnswering, ErrorClass(err))
	}
	defer conn.Close()
	if deadline, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(deadline)
	}
	if _, err := conn.Write([]byte{5, 1, 0}); err != nil {
		return fmt.Errorf("%w: sending the greeting: %s", ErrProxyNotAnswering, ErrorClass(err))
	}
	reply := make([]byte, 2)
	if _, err := io.ReadFull(conn, reply); err != nil {
		return fmt.Errorf("%w: reading the reply: %s", ErrProxyNotAnswering, ErrorClass(err))
	}
	if reply[0] != 5 || reply[1] != 0 {
		return fmt.Errorf("%w: it replied %#x %#x", ErrProxyNotAnswering, reply[0], reply[1])
	}
	return nil
}
