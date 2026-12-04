package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/BSVanon/Anvil/internal/config"
	"github.com/BSVanon/Anvil/internal/txrelay"
)

const fallbackPublishRate uint64 = 100

type miningFee struct {
	Satoshis uint64 `json:"satoshis"`
	Bytes    uint64 `json:"bytes"`
}
type policyEnvelope struct {
	MiningFee miningFee `json:"miningFee"`
	Policy    *struct {
		MiningFee miningFee `json:"miningFee"`
	} `json:"policy"`
}

func publishBroadcasters(configPath string) ([]config.BroadcasterConfig, error) {
	if configPath == "" {
		endpoints := config.DefaultBroadcasters()
		if len(endpoints) == 0 {
			return nil, errors.New("no default transaction broadcasters configured")
		}
		return endpoints, nil
	}
	cfg, err := config.Load(configPath)
	if err != nil {
		return nil, err
	}
	if err := configureNetwork(cfg); err != nil {
		return nil, err
	}
	if len(cfg.ARC.Broadcasters) == 0 {
		return nil, errors.New("node config exports no transaction broadcasters")
	}
	return append([]config.BroadcasterConfig(nil), cfg.ARC.Broadcasters...), nil
}

func choosePublishRate(ctx context.Context, override uint64, endpoints []config.BroadcasterConfig, client *http.Client) (uint64, string) {
	if override != 0 {
		return override, "--sat-per-kb"
	}
	for _, endpoint := range endpoints {
		if endpoint.Kind != txrelay.BroadcasterARC {
			continue
		}
		rate, err := fetchMiningRate(ctx, endpoint, client)
		if err == nil && rate > 0 {
			return rate, "first ARC /v1/policy"
		}
		break
	}
	return fallbackPublishRate, "fallback (ARC policy unavailable)"
}

func fetchMiningRate(parent context.Context, endpoint config.BroadcasterConfig, client *http.Client) (uint64, error) {
	ctx, cancel := context.WithTimeout(parent, 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(endpoint.URL, "/")+"/v1/policy", nil)
	if err != nil {
		return 0, err
	}
	if endpoint.APIKey != "" {
		req.Header.Set("Authorization", "Bearer "+endpoint.APIKey)
	}
	if client == nil {
		client = trustedHTTP(0)
	}
	resp, err := client.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return 0, fmt.Errorf("policy returned HTTP %d", resp.StatusCode)
	}
	limited := io.LimitReader(resp.Body, (1<<20)+1)
	raw, err := io.ReadAll(limited)
	if err != nil {
		return 0, err
	}
	if len(raw) > 1<<20 {
		return 0, errors.New("policy exceeds 1 MiB")
	}
	var envelope policyEnvelope
	if err := json.Unmarshal(raw, &envelope); err != nil {
		return 0, err
	}
	fee := envelope.MiningFee
	if envelope.Policy != nil && fee.Bytes == 0 {
		fee = envelope.Policy.MiningFee
	}
	if fee.Satoshis == 0 || fee.Bytes == 0 {
		return 0, errors.New("policy has no usable miningFee")
	}
	if fee.Satoshis > (^uint64(0)-fee.Bytes+1)/1000 {
		return 0, errors.New("policy miningFee overflows")
	}
	return (fee.Satoshis*1000 + fee.Bytes - 1) / fee.Bytes, nil
}
