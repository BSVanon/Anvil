package txrelay

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"
)

type capturedReply struct {
	Status      int    `json:"status"`
	ContentType string `json:"content_type"`
	Body        string `json:"body"`
}

type capturedTx struct {
	TxID   string `json:"txid"`
	RawHex string `json:"raw_hex"`
	EFHex  string `json:"ef_hex"`
}

func loadCapturedReply(t *testing.T, name string) capturedReply {
	t.Helper()
	body, err := os.ReadFile("testdata/" + name + ".json")
	if err != nil {
		t.Fatal(err)
	}
	var reply capturedReply
	if err := json.Unmarshal(body, &reply); err != nil {
		t.Fatal(err)
	}
	return reply
}

func loadCapturedTx(t *testing.T) (capturedTx, []byte, []byte) {
	t.Helper()
	body, err := os.ReadFile("testdata/capture_transaction.json")
	if err != nil {
		t.Fatal(err)
	}
	var fixture capturedTx
	if err := json.Unmarshal(body, &fixture); err != nil {
		t.Fatal(err)
	}
	raw, err := hex.DecodeString(fixture.RawHex)
	if err != nil {
		t.Fatal(err)
	}
	ef, err := hex.DecodeString(fixture.EFHex)
	if err != nil {
		t.Fatal(err)
	}
	return fixture, raw, ef
}

func capturedHTTPReply(reply capturedReply) *http.Response {
	response := fixResponse(reply.Status, reply.Body)
	response.Header.Set("Content-Type", reply.ContentType)
	return response
}

func TestMinedResubmissionFixturesResolveAcrossKinds(t *testing.T) {
	oldInterval, oldWindow := bsvPollInterval, bsvPollWindow
	bsvPollInterval, bsvPollWindow = time.Millisecond, 4*time.Millisecond
	t.Cleanup(func() { bsvPollInterval, bsvPollWindow = oldInterval, oldWindow })

	tx, raw, ef := loadCapturedTx(t)
	info := loadCapturedReply(t, "probe_whatsonchain_txinfo")
	tests := []struct {
		name, kind, submit, query string
		input                     []byte
		status                    int
		body                      string
	}{
		{"ARC 200 raw", BroadcasterARC, "arc_gorillapool_raw", "probe_arc_status", raw, 0, ""},
		{"ARC 200 EF", BroadcasterARC, "arc_gorillapool_ef", "probe_arc_status", ef, 0, ""},
		{"ARC 462", BroadcasterARC, "", "probe_arc_status", raw, 462, `{"detail":"spent input"}`},
		{"ARC 466", BroadcasterARC, "", "probe_arc_status", raw, 466, `{"detail":"conflict"}`},
		{"lifecycle 400 promoted 462", BroadcasterBSVBroadcaster, "", "probe_bsv_broadcaster_status", raw, 400, `{"status":462,"txid":"` + tx.TxID + `"}`},
		{"lifecycle raw 460", BroadcasterBSVBroadcaster, "bsv_broadcaster_raw", "probe_bsv_broadcaster_status", raw, 0, ""},
		{"lifecycle EF 202", BroadcasterBSVBroadcaster, "bsv_broadcaster_ef", "probe_bsv_broadcaster_status", ef, 0, ""},
		{"raw service missing inputs", BroadcasterWhatsOnChain, "whatsonchain_raw", "", raw, 0, ""},
		{"JSON service minus 27", BroadcasterBitails, "", "", raw, 201, `{"error":{"code":-27,"message":"already known"}}`},
		{"JSON service missing inputs", BroadcasterBitails, "bitails_raw", "", raw, 0, ""},
		{"accepted mined response", BroadcasterBananaBlocks, "bananablocks_raw", "", raw, 0, ""},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			submit := capturedReply{Status: test.status, ContentType: "application/json", Body: test.body}
			if test.submit != "" {
				submit = loadCapturedReply(t, test.submit)
			}
			var query capturedReply
			if test.query != "" {
				query = loadCapturedReply(t, test.query)
			}
			client := fixClient(BroadcasterEndpoint{Kind: test.kind, URL: "https://status.invalid"}, func(request *http.Request) (*http.Response, error) {
				if request.Method == http.MethodGet {
					if test.query == "" {
						return fixResponse(http.StatusNotFound, "not found"), nil
					}
					return capturedHTTPReply(query), nil
				}
				return capturedHTTPReply(submit), nil
			})
			client.SetStatusInfoFetcher(func(context.Context, string) ([]byte, error) {
				return []byte(info.Body), nil
			})
			response, err := client.SubmitContextWithOptions(context.Background(), test.input, SubmitOptions{ResolveDuplicates: true})
			if err != nil {
				t.Fatal(err)
			}
			if response.TxID != tx.TxID || response.Status != "MINED" || !response.AlreadyKnown {
				t.Fatalf("response = %+v, want bound MINED already-known", response)
			}
		})
	}
}

func TestDuplicateProbeOnlyConvertsBoundNetworkVerdicts(t *testing.T) {
	_, raw, _ := loadCapturedTx(t)
	input := makeSubmitInput(raw)
	tests := []struct {
		name, queryBody, infoBody string
		queryStatus               int
		wantStatus                string
	}{
		{"double spend remains nonfinal", `{"txid":"` + input.txid + `","txStatus":"DOUBLE_SPEND_ATTEMPTED"}`, "", 200, "DOUBLE_SPEND_ATTEMPTED"},
		{"not found preserves original", "not found", "", 404, "DOUBLE_SPEND_ATTEMPTED"},
		{"txid mismatch preserves original", "not found", `{"txid":"` + strings.Repeat("0", 64) + `","blockheight":10}`, 404, "DOUBLE_SPEND_ATTEMPTED"},
		{"zero height is not mined", `{"txid":"` + input.txid + `","txStatus":"MINED","blockHeight":0}`, "", 200, "DOUBLE_SPEND_ATTEMPTED"},
		{"positive height converts", `{"txid":"` + input.txid + `","txStatus":"MINED","blockHeight":10}`, "", 200, "MINED"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			client := fixClient(BroadcasterEndpoint{Kind: BroadcasterARC, URL: "https://status.invalid"}, func(request *http.Request) (*http.Response, error) {
				if request.Method == http.MethodGet {
					return fixResponse(test.queryStatus, test.queryBody), nil
				}
				return fixResponse(http.StatusOK, `{"txid":"`+input.txid+`","txStatus":"DOUBLE_SPEND_ATTEMPTED"}`), nil
			})
			client.SetStatusInfoFetcher(func(context.Context, string) ([]byte, error) {
				if test.infoBody == "" {
					return nil, errors.New("not found")
				}
				return []byte(test.infoBody), nil
			})
			response, err := client.SubmitContextWithOptions(context.Background(), raw, SubmitOptions{ResolveDuplicates: true})
			if err != nil || response.Status != test.wantStatus {
				t.Fatalf("response=%+v error=%v, want %s", response, err, test.wantStatus)
			}
			if (test.wantStatus == "MINED") != response.AlreadyKnown {
				t.Fatalf("AlreadyKnown=%v for %s", response.AlreadyKnown, test.wantStatus)
			}
		})
	}
}

func TestStatusProbeHasIndependentBoundAndRespectsCaller(t *testing.T) {
	if statusProbeTimeout != 5*time.Second {
		t.Fatalf("status probe timeout = %v, want 5s", statusProbeTimeout)
	}
	_, raw, _ := loadCapturedTx(t)
	deadline := make(chan time.Duration, 1)
	client := fixClient(BroadcasterEndpoint{Kind: BroadcasterWhatsOnChain, URL: "https://status.invalid"}, func(*http.Request) (*http.Response, error) {
		return fixResponse(http.StatusBadGateway, "unavailable"), nil
	})
	client.SetStatusInfoFetcher(func(ctx context.Context, _ string) ([]byte, error) {
		until, ok := ctx.Deadline()
		if !ok {
			deadline <- 0
		} else {
			deadline <- time.Until(until)
		}
		return nil, errors.New("not found")
	})
	if _, err := client.SubmitContextWithOptions(context.Background(), raw, SubmitOptions{ResolveDuplicates: true}); err == nil {
		t.Fatal("all-failed walk unexpectedly succeeded")
	}
	if remaining := <-deadline; remaining <= 0 || remaining > statusProbeTimeout {
		t.Fatalf("probe deadline remaining = %v", remaining)
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := client.SubmitContextWithOptions(ctx, raw, SubmitOptions{ResolveDuplicates: true}); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled submit error = %v", err)
	}
}

func TestWidenedKnownTextExcludesAmbiguousInputFailures(t *testing.T) {
	for body, want := range map[string]bool{
		`{"message":"txn-already-in-mempool"}`: true,
		`{"code":257}`:                         true,
		`{"code":"257"}`:                       true,
		`"Missing inputs"`:                     false,
		`"missing-inputs"`:                     false,
		`"mempool conflict"`:                   false,
	} {
		if got := widenedAlreadyKnown([]byte(body)); got != want {
			t.Errorf("widenedAlreadyKnown(%s) = %v, want %v", body, got, want)
		}
	}
}
