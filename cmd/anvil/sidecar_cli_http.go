package main

import (
	"errors"
	"io"
	"net/http"
	"os"
	"time"

	"github.com/BSVanon/Anvil/internal/config"
	"github.com/BSVanon/Anvil/internal/netguard"
	"github.com/BSVanon/Anvil/internal/sidecar"
	"golang.org/x/sys/unix"
)

func sidecarAdminCall(cfg *config.Config, method, path string, body []byte) (map[string]any, error) {
	addresses, err := identityStatusAddresses(cfg.Node.APIListen)
	if err != nil {
		return nil, err
	}
	rememberOperatorNode(cfg)
	client := operatorLoopbackHTTP(10 * time.Second)
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	defer client.CloseIdleConnections()
	scheme := "http"
	if cfg.API.TLSCert != "" && cfg.API.TLSKey != "" {
		pinned, err := readIdentityPinnedCertificate(cfg.API.TLSCert)
		if err != nil {
			return nil, err
		}
		transport := netguard.LoopbackTransportVerified(netguard.TimeoutOptions(client.Timeout), verifyNodeListener)
		pinLocalCertificate(transport, pinned)
		client.Transport = transport
		scheme = "https"
	}
	return operatorCLIRequest(client, cfg.API.AuthToken, method, scheme+"://"+addresses[0], path, body, true)
}

func readSidecarInput(path string) ([]byte, error) {
	const message = "sidecar JSON file must be a readable regular file of at most 1 MiB"
	f, err := os.OpenFile(path, os.O_RDONLY|unix.O_NONBLOCK, 0)
	if err != nil {
		return nil, errors.New(message)
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() > sidecar.MaxInputBytes {
		return nil, errors.New(message)
	}
	data, err := io.ReadAll(io.LimitReader(f, sidecar.MaxInputBytes+1))
	if err != nil || len(data) > sidecar.MaxInputBytes {
		return nil, errors.New(message)
	}
	return data, nil
}
