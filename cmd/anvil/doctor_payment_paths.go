package main

import (
	"slices"

	"github.com/BSVanon/Anvil/internal/api"
	"github.com/BSVanon/Anvil/internal/config"
	"github.com/BSVanon/Anvil/internal/doctor"
)

func doctorX402DiscoveryCheck(cfg *config.Config, apiURL string) int {
	x402Resp := httpGet(apiURL + "/.well-known/x402")
	if cfg.API.PaymentSatoshis > 0 {
		if x402Resp != nil {
			pass("x402 discovery responding")
			return 0
		}
		fail("x402 discovery not responding (payment_satoshis=%d but /.well-known/x402 returns 404)", cfg.API.PaymentSatoshis)
		return 1
	}
	if x402Resp == nil {
		pass("x402 disabled (payment_satoshis=0)")
	}
	return 0
}

func doctorX402DiscoveryCheckWithReport(cfg *config.Config, apiURL string, response map[string]interface{}) int {
	for _, result := range doctorOperatorResults(response) {
		if result.ID != "x402.discovery" {
			continue
		}
		switch result.Status {
		case doctor.StatusOK:
			pass("x402 discovery responding")
		case doctor.StatusFail:
			fail("x402 discovery: %s", result.Summary)
			return 1
		case doctor.StatusSkipped:
			if result.Code == doctor.CodeNotConfigured {
				skip("x402 discovery: not configured")
			} else {
				skip("x402 discovery: %s", result.Summary)
			}
		}
		return 0
	}
	return doctorX402DiscoveryCheck(cfg, apiURL)
}

func doctorPaymentPathCheckWithReport(cfg *config.Config, apiURL string, response map[string]interface{}) int {
	var discovery, arc doctor.Result
	for _, result := range doctorOperatorResults(response) {
		switch result.ID {
		case "payment_paths.discovery":
			discovery = result
		case "payment_paths.arc_enabled":
			arc = result
		}
	}
	if discovery.ID == "" {
		return doctorPaymentPathCheckWithDiscovery(cfg, httpGet(apiURL+"/.well-known/x402"))
	}
	issues := 0
	if arc.Status == doctor.StatusWarn {
		warn("clients can't pay priced routes because the node refuses BRC-121 and X-Bsv-Payment without ARC — enable [arc]")
		issues = 1
	}
	switch discovery.Status {
	case doctor.StatusOK:
		if arc.Status == doctor.StatusOK {
			pass("priced routes are published in x402 discovery, and ARC is enabled for BRC-121 and X-Bsv-Payment")
		} else {
			pass("priced routes are published in x402 discovery")
		}
	case doctor.StatusWarn:
		warn("priced routes have no available payment path — check identity, wallet, and payment configuration")
		issues = 1
	case doctor.StatusSkipped:
		if discovery.Code == doctor.CodeNotConfigured {
			skip("payment paths discovery: not configured")
		} else {
			skip("payment paths discovery: %s", discovery.Summary)
		}
	}
	return issues
}

func doctorPaymentPathCheckWithDiscovery(cfg *config.Config, discovery map[string]interface{}) int {
	if !hasConfiguredRoutePrice(cfg, api.HandlerPricedPaths()...) {
		return 0
	}
	if !cfg.ARC.Enabled {
		warn("clients can't pay priced routes because the node refuses BRC-121 and X-Bsv-Payment without ARC — enable [arc]")
		return 1
	}
	if discoveryHasPricedRoute(discovery) {
		pass("priced routes are published in x402 discovery, and ARC is enabled for BRC-121 and X-Bsv-Payment")
		return 0
	}
	warn("priced routes have no available payment path — check identity, wallet, and payment configuration")
	return 1
}

func hasConfiguredRoutePrice(cfg *config.Config, excludedPaths ...string) bool {
	if cfg.API.PaymentSatoshis > 0 {
		return true
	}
	for path, price := range cfg.API.EndpointPrices {
		if price > 0 && !slices.Contains(excludedPaths, path) {
			return true
		}
	}
	return false
}

func discoveryHasPricedRoute(discovery map[string]interface{}) bool {
	endpoints, _ := discovery["endpoints"].([]interface{})
	for _, endpoint := range endpoints {
		route, _ := endpoint.(map[string]interface{})
		if price, _ := route["price"].(float64); price > 0 {
			return true
		}
	}
	return false
}
