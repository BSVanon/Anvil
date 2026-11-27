package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/BurntSushi/toml"
)

var identityClient = &http.Client{Timeout: 10 * time.Second}

func verifyRunningIdentity(configContents []byte, expected string) error {
	var decoded struct {
		Node struct {
			APIListen string `toml:"api_listen"`
		} `toml:"node"`
	}
	if _, err := toml.NewDecoder(bytes.NewReader(configContents)).Decode(&decoded); err != nil {
		return errors.New("cannot read imported API listen address")
	}
	port, err := identityListenPort(decoded.Node.APIListen)
	if err != nil {
		return err
	}
	// Always use loopback, regardless of the configured bind host.
	url := "http://127.0.0.1:" + port + "/status"
	resp, err := identityClient.Get(url)
	if err != nil {
		return fmt.Errorf("GET local /status: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("local /status returned HTTP %d", resp.StatusCode)
	}
	var status struct {
		IdentityKey string `json:"identity_key"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&status); err != nil {
		return errors.New("local /status returned invalid JSON")
	}
	if status.IdentityKey != expected {
		return fmt.Errorf("local /status identity is %q, want imported public key %q", status.IdentityKey, expected)
	}
	return nil
}

func identityListenPort(listen string) (string, error) {
	if listen == "" {
		listen = "0.0.0.0:9333"
	}
	_, port, err := net.SplitHostPort(listen)
	if err != nil {
		if !strings.Contains(listen, ":") {
			port = listen
		} else {
			return "", errors.New("imported config has an invalid api_listen address")
		}
	}
	n, err := strconv.Atoi(port)
	if err != nil || n < 1 || n > 65535 {
		return "", errors.New("imported config has an invalid api_listen port")
	}
	return port, nil
}
