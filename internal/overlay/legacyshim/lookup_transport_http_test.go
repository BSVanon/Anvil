package legacyshim_test

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"testing"

	"github.com/BSVanon/Anvil/internal/overlay/legacyshim"
	"github.com/BSVanon/Anvil/internal/overlay/lookupguard"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-sdk/overlay/lookup"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/stretchr/testify/require"
)

func TestLookupTransportBoundedOptInHeaders(t *testing.T) {
	for _, countTruncated := range []bool{false, true} {
		name := "within_count"
		if countTruncated {
			name = "over_count"
		}
		t.Run(name, func(t *testing.T) {
			eng, store := newTransportEngine()
			first := store.add(t, 1, 1)
			oversized := store.add(t, 2, 9<<20)
			selected := []*transaction.Outpoint{first, oversized}
			if countTruncated {
				for i := range 9_999 {
					selected = append(selected, &transaction.Outpoint{Index: uint32(i)})
				}
			}
			registerTransportFormulas(eng, selected, true)
			for _, route := range transportRoutes(eng, &legacyshim.Shim{Engine: eng}) {
				t.Run(route.name, func(t *testing.T) {
					question := transportQuestion("{}")
					ordinary, optIn := route.post(question, "", false), route.post(question, "", true)
					require.Equal(t, []string{first.String()}, transportOutputs(t, ordinary))
					require.Equal(t, ordinary.Code, optIn.Code)
					require.Equal(t, ordinary.Body.Bytes(), optIn.Body.Bytes())
					require.Empty(t, ordinary.Header().Get(lookupguard.CompleteHeader))
					require.Equal(t, "false", optIn.Header().Get(lookupguard.CompleteHeader))
					require.Empty(t, optIn.Header().Get(lookupguard.TotalHeader))
					require.Equal(t, "1", ordinary.Header().Get(lookupguard.OmittedHeader))
					if countTruncated {
						require.Equal(t, "true", ordinary.Header().Get(lookupguard.TruncatedHeader))
						require.Equal(t, "10000", ordinary.Header().Get(lookupguard.CursorHeader))
					} else {
						require.Empty(t, ordinary.Header().Get(lookupguard.TruncatedHeader))
						require.Empty(t, ordinary.Header().Get(lookupguard.CursorHeader))
					}
					for _, name := range []string{lookupguard.CursorHeader, lookupguard.TruncatedHeader, lookupguard.OmittedHeader} {
						require.Equal(t, ordinary.Header().Values(name), optIn.Header().Values(name), name)
					}
				})
			}
		})
	}
}

func TestLookupTransportCanonicalEmptyList(t *testing.T) {
	eng, _ := newTransportEngine()
	eng.RegisterLookupService(transportServiceName, transportLookup{run: func(context.Context, *lookup.LookupQuestion) (*lookup.LookupAnswer, error) {
		return &lookup.LookupAnswer{Type: lookup.AnswerTypeOutputList}, nil
	}})
	route := transportRoutes(eng, &legacyshim.Shim{Engine: eng})[0]
	for _, optIn := range []bool{false, true} {
		w := route.post(transportQuestion("{}"), "", optIn)
		require.Equal(t, http.StatusOK, w.Code)
		require.Contains(t, w.Body.String(), `"outputs":[]`, "opt-in %v", optIn)
	}
}

// The fixture implements the public error contract structurally so the
// HTTP regression also runs against the transport before it recognized it.
type transportLookupError string

func (e transportLookupError) Error() string         { return "fixture private detail" }
func (e transportLookupError) PublicCode() string    { return string(e) }
func (e transportLookupError) HTTPStatus() int       { return http.StatusBadRequest }
func (e transportLookupError) PublicMessage() string { return "query rejected" }

type transportCompleteLookup struct{ transportLookup }

func (s transportCompleteLookup) LookupAll(ctx context.Context, question *lookup.LookupQuestion) ([]lookup.LookupFormula, int, bool, error) {
	_, err := s.Lookup(ctx, question)
	return nil, 0, false, err
}

func TestLookupTransportTypedErrors(t *testing.T) {
	for _, tc := range []struct {
		name, code, message string
		err                 error
	}{
		{name: "too_broad", code: "query_too_broad", message: "query rejected", err: transportLookupError("query_too_broad")},
		{name: "bad_exact", code: "bad_exact_query", message: "query rejected", err: transportLookupError("bad_exact_query")},
		{name: "untyped", message: "lookup failed", err: errors.New("fixture private detail")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			eng, _ := newTransportEngine()
			service := transportLookup{run: func(context.Context, *lookup.LookupQuestion) (*lookup.LookupAnswer, error) {
				return nil, fmt.Errorf("service lookup: %w", tc.err)
			}}
			type requestMode struct {
				name     string
				optIn    bool
				provider engine.LookupService
			}
			modes := []requestMode{
				{"ordinary", false, service},
				{"bounded_opt_in", true, service},
			}
			if tc.code != "" {
				modes = append(modes, requestMode{"enumerating_opt_in", true, transportCompleteLookup{service}})
			}
			for _, mode := range modes {
				t.Run(mode.name, func(t *testing.T) {
					eng.RegisterLookupService(transportServiceName, mode.provider)
					for _, route := range transportRoutes(eng, &legacyshim.Shim{Engine: eng}) {
						if route.binary {
							continue
						}
						t.Run(route.name, func(t *testing.T) {
							w := route.post(transportQuestion("{}"), "", mode.optIn)
							require.Equal(t, http.StatusBadRequest, w.Code, w.Body.String())
							codeMember := ""
							if tc.code != "" {
								codeMember = fmt.Sprintf(`,"code":%q`, tc.code)
							}
							want := fmt.Sprintf(`{"status":"error","message":%q%s}`, tc.message, codeMember)
							if route.name == "legacy" {
								want = fmt.Sprintf(`{"error":%q%s}`, tc.message, codeMember)
							}
							require.JSONEq(t, want, w.Body.String())
						})
					}
				})
			}
		})
	}
}
