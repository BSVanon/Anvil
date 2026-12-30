package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"time"

	"github.com/BSVanon/Anvil/internal/api"
	"github.com/BSVanon/Anvil/internal/config"
)

func doctorOverlayCompletionStep(options doctorOptions, cfg *config.Config, apiURL string) {
	if !options.yes || options.noFix || !cfg.Overlay.Enabled || cfg.API.AuthToken == "" {
		return
	}
	step("Retrying overlay index completion")
	client := doctorStatusClient(apiURL, 2*time.Minute)
	request := func(method string) (*http.Response, error) {
		req, err := http.NewRequest(method, apiURL+"/admin/doctor/overlay-completion", nil)
		if err != nil {
			return nil, err
		}
		req.Header.Set("Authorization", "Bearer "+cfg.API.AuthToken)
		return client.Do(req)
	}
	resp, err := request(http.MethodPost)
	if err != nil {
		warn("overlay index completion repair unavailable")
		return
	}
	var reply struct{ Code string }
	if resp.StatusCode == http.StatusServiceUnavailable {
		_ = json.NewDecoder(io.LimitReader(resp.Body, 4096)).Decode(&reply)
	}
	_ = resp.Body.Close()
	if reply.Code == api.OverlayCompletionRepairBusyCode {
		warn("overlay index completion repair busy, retry")
		return
	}
	if resp.StatusCode != http.StatusNoContent {
		warn("overlay index completion repair unavailable")
		return
	}
	resp, err = request(http.MethodGet)
	if err != nil {
		warn("overlay index completion repair unavailable")
		return
	}
	defer resp.Body.Close()
	var result api.OverlayCompletionRepair
	if resp.StatusCode != http.StatusOK || json.NewDecoder(io.LimitReader(resp.Body, 8<<20)).Decode(&result) != nil {
		warn("overlay index completion repair unavailable")
		return
	}
	for _, entry := range result.Abandoned {
		point := entry.Txid.String()
		if entry.Vout != nil {
			point = fmt.Sprintf("%s.%d", point, *entry.Vout)
		}
		fmt.Printf("  unresolved %q %s %q %q\n", entry.Topic, point, entry.Service, entry.ErrorClass)
	}
}
