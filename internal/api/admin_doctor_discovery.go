package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
)

type doctorPaidRoute struct{ method, path string }

// mountPaidRoute records where the route price is enforced, independently
// of whether the discovery catalog includes the route.
func (s *Server) mountPaidRoute(pattern string, handler http.HandlerFunc) {
	s.mux.HandleFunc(pattern, handler)
	s.paidRoutePatterns = append(s.paidRoutePatterns, pattern)
}

func (s *Server) doctorChargedRoutes() map[doctorPaidRoute]struct{} {
	pg := s.paymentGate
	charged := make(map[doctorPaidRoute]struct{})
	if pg == nil {
		return charged
	}
	add := func(method, path string) { charged[doctorPaidRoute{method, path}] = struct{}{} }
	for _, pattern := range s.paidRoutePatterns {
		method, path, _ := strings.Cut(pattern, " ")
		request := &http.Request{Method: method, URL: &url.URL{Path: path}}
		if strings.Contains(path, "{") {
			// Overrides are exact URL paths. A pattern-keyed override does
			// not replace the default charged for concrete requests.
			if pg.priceSats > 0 && pg.payeeScriptHex != "" {
				add(method, path)
			}
			for concrete, price := range pg.endpointPrices {
				if price > 0 && concrete != path && (PaidEndpoint{Method: method, Path: path}).matchesConcretePath(s.mux, concrete) {
					add(method, concrete)
				}
			}
		} else if pg.nodePayee(request) != nil || pg.doctorHasTopicPrice(request) {
			add(method, path)
		}
	}
	if storagePriced(s) {
		for path := range handlerPricedPaths {
			add(http.MethodPost, path)
		}
	}
	if relayPriced(s) &&
		s.relayGateCanCharge(&http.Request{URL: &url.URL{Path: "/relay/q"}}, s.relayOrNil()) {
		add(http.MethodPost, "/relay/q")
	}
	if store := s.queueStore(); store != nil && pg.payeeScriptHex != "" {
		for path, price := range pg.endpointPrices {
			id, queue := strings.CutPrefix(path, "/q/")
			if !queue || id == "" || strings.Contains(id, "/") || price <= 0 {
				continue
			}
			if _, active := store.PaidQueue(id); active {
				add(http.MethodPost, path)
			}
		}
		if pg.priceSats > 0 {
			store.VisitActivePaidQueues(func(id string) {
				path := "/q/" + id
				if pg.priceForPath(path) > 0 {
					add(http.MethodPost, path)
				}
			})
		}
	}
	for _, paid := range s.advertisedSidecarPayments() {
		for _, method := range sidecarMethods(paid.entry) {
			add(method, "/svc/"+paid.entry.Name+"/...")
		}
	}
	return charged
}

func (pg *PaymentGate) doctorHasTopicPrice(r *http.Request) bool {
	if pg.resolver == nil || (!pg.allowPassthrough && !pg.allowSplit) || !isAppContentRoute(r) {
		return false
	}
	return pg.resolver.store.AnyTopicRule(func(topic string) bool {
		query := url.Values{"topic": {topic}}
		r.URL.RawQuery = query.Encode()
		payees, _, disabled, err := pg.resolvePayees(r)
		if err != nil || disabled {
			return false
		}
		for _, payee := range payees {
			if payee.AmountSats > 0 {
				return true
			}
		}
		return false
	})
}

func (s *Server) adminPaymentDiscovery(ctx context.Context) (configured, present bool) {
	charged := s.doctorChargedRoutes()
	return len(charged) > 0, len(charged) > 0 && s.doctorDiscoveryCovers(ctx, charged)
}

func (s *Server) doctorDiscoveryCovers(ctx context.Context, charged map[doctorPaidRoute]struct{}) bool {
	recorder := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodGet, "/.well-known/x402", nil).WithContext(ctx)
	s.handleX402Discovery(recorder, request)
	if recorder.Code != http.StatusOK {
		return false
	}
	var discovery struct {
		Endpoints []struct {
			Method string `json:"method"`
			Path   string `json:"path"`
			Price  int64  `json:"price"`
			Varies bool   `json:"price_varies"`
		} `json:"endpoints"`
	}
	if json.NewDecoder(recorder.Body).Decode(&discovery) != nil {
		return false
	}
	covered := make(map[doctorPaidRoute]struct{})
	for _, endpoint := range discovery.Endpoints {
		if endpoint.Price <= 0 && !endpoint.Varies {
			continue
		}
		for route := range charged {
			if endpoint.Method == route.method && (endpoint.Path == route.path ||
				(PaidEndpoint{Method: endpoint.Method, Path: endpoint.Path}).matchesConcretePath(s.mux, route.path)) {
				covered[route] = struct{}{}
			}
		}
	}
	return len(covered) == len(charged)
}
