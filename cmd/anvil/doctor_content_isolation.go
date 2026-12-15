package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"time"

	"github.com/BSVanon/Anvil/internal/config"
	"github.com/BSVanon/Anvil/internal/doctor"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
)

func doctorContentIsolationIdentity(wif string) string {
	key, err := ec.PrivateKeyFromWif(wif)
	if err != nil {
		return ""
	}
	return fmt.Sprintf("%x", key.PubKey().Compressed())
}

func probeContentIsolationIdentity(ctx context.Context, endpoint string) (string, error) {
	return probeContentIsolationIdentityWithClient(ctx, endpoint, probeHTTP(endpoint, 5*time.Second))
}

func probeContentIsolationIdentityWithClient(ctx context.Context, endpoint string, base *http.Client) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return "", err
	}
	client := *base
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= http.StatusMultipleChoices && resp.StatusCode < http.StatusBadRequest {
		return "", doctor.ErrContentIsolationRedirect
	}
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusPaymentRequired {
		return "", doctor.ErrContentIsolationAccessControlled
	}
	if resp.StatusCode != http.StatusOK {
		return "", errors.New("identity probe failed")
	}
	var body struct {
		Identity string `json:"identity_key"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 64<<10)).Decode(&body); err != nil || body.Identity == "" {
		return "", errors.New("identity unavailable")
	}
	return body.Identity, nil
}

func doctorContentIsolationChecks(cfg *config.Config) {
	result := doctor.ContentIsolationResult(context.Background(), doctor.Inputs{
		ContentIsolatedHost: cfg.Content.IsolatedHost,
		NodeIdentity:        doctorContentIsolationIdentity(cfg.Identity.WIF),
		IsolationProbe:      probeContentIsolationIdentity,
	})
	writeDoctorContentIsolationResult(result, cfg.Content.IsolatedHost)
}

func writeDoctorContentIsolationResult(result doctor.Result, host string) {
	switch result.Status {
	case doctor.StatusSkipped:
		skip("content isolation: off")
	case doctor.StatusOK:
		pass("content isolation wildcard: %s", host)
	default:
		switch result.Fields["state"] {
		case doctor.ContentIsolationStateRedirect:
			warn("content isolation: the label host redirects instead of serving this node in place")
		case doctor.ContentIsolationStateAccessControlled:
			warn("content isolation: reached a node but /status is priced or gated, so its identity could not be confirmed")
		case doctor.ContentIsolationStateIdentityMismatch:
			warn("content isolation: the label host serves a different node identity")
		default:
			warn("wildcard DNS or certificate for *.%s not working", host)
		}
	}
}
