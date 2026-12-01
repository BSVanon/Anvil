package txsource

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

const (
	MaxConfirmedHistoryPage = 1000
	maxHistoryResponseBytes = 1 << 20
	maxHistoryCursorBytes   = 16 << 10
)

type ConfirmedHistoryEntry struct {
	Txid   string
	Height uint64
}

type ConfirmedHistoryPage struct {
	Entries    []ConfirmedHistoryEntry
	NextCursor string
	Tip        uint64
	ServerDate time.Time
}

// AddressHistoryProvider is deliberately page-oriented. Its cursor belongs
// to one caller's scan and is never persisted by the provider.
type AddressHistoryProvider interface {
	ConfirmedHistory(context.Context, string, string, int) (ConfirmedHistoryPage, error)
}

type confirmedHistoryWire struct {
	Result []struct {
		Txid   string `json:"tx_hash"`
		Height uint64 `json:"height"`
	} `json:"result"`
	NextPageToken string `json:"nextPageToken"`
	Error         string `json:"error"`
}

// ConfirmedHistory reads WhatsOnChain's documented confirmed-only address
// history in descending order. On the first page it also records the same
// indexer's claimed chain tip.
func (p *Providers) ConfirmedHistory(ctx context.Context, address, cursor string, limit int) (ConfirmedHistoryPage, error) {
	if p == nil || p.woc == nil {
		return ConfirmedHistoryPage{}, ErrMiss
	}
	if limit < 1 || limit > MaxConfirmedHistoryPage || len(cursor) > maxHistoryCursorBytes {
		return ConfirmedHistoryPage{}, errors.New("invalid confirmed-history page request")
	}
	page := ConfirmedHistoryPage{}
	if cursor == "" {
		body, _, err := p.historyGET(ctx, p.woc.base+"/chain/info", maxProviderMetadataBytes)
		if err != nil {
			return page, err
		}
		var info struct {
			Blocks uint64 `json:"blocks"`
		}
		if json.Unmarshal(body, &info) != nil || info.Blocks == 0 {
			return page, errors.New("provider returned invalid chain tip")
		}
		page.Tip = info.Blocks
	}
	values := url.Values{"order": {"desc"}, "limit": {strconv.Itoa(limit)}}
	if cursor != "" {
		values.Set("token", cursor)
	}
	target := p.woc.base + "/address/" + url.PathEscape(address) + "/confirmed/history?" + values.Encode()
	body, date, err := p.historyGET(ctx, target, maxHistoryResponseBytes)
	if err != nil {
		if cursor == "" && errors.Is(err, errProviderNotFound) {
			return page, nil
		}
		return ConfirmedHistoryPage{}, err
	}
	page.ServerDate = date
	var decoded confirmedHistoryWire
	if json.Unmarshal(body, &decoded) != nil || decoded.Error != "" || len(decoded.Result) > limit || len(decoded.NextPageToken) > maxHistoryCursorBytes {
		return ConfirmedHistoryPage{}, errors.New("provider returned invalid confirmed history")
	}
	page.NextCursor = decoded.NextPageToken
	page.Entries = make([]ConfirmedHistoryEntry, 0, len(decoded.Result))
	for _, entry := range decoded.Result {
		page.Entries = append(page.Entries, ConfirmedHistoryEntry{Txid: strings.ToLower(entry.Txid), Height: entry.Height})
	}
	return page, nil
}

func (p *Providers) historyGET(ctx context.Context, target string, limit int64) ([]byte, time.Time, error) {
	var body []byte
	var date time.Time
	probe := func(_ int) (bool, *GateRefusal, error) {
		if err := p.woc.gate.refusal(p.woc.name); err != nil {
			var refusal *GateRefusal
			if errors.As(err, &refusal) && !refusal.DailyCap && !refusal.Cooldown {
				return false, refusal, nil
			}
			return false, nil, err
		}
		var err error
		body, date, err = p.woc.historyGETNow(ctx, target, limit)
		return err == nil, nil, err
	}
	done, refusal, err := probe(0)
	if err != nil || done {
		return body, date, err
	}
	if refusal == nil {
		return nil, time.Time{}, ErrMiss
	}
	done, err = WaitForPacedProviders(ctx, []PacedProvider{{Index: 0, Until: refusal.Until}}, probe)
	if err != nil {
		return nil, time.Time{}, err
	}
	if !done {
		return nil, time.Time{}, ErrMiss
	}
	return body, date, nil
}

func (c *client) historyGETNow(ctx context.Context, target string, limit int64) ([]byte, time.Time, error) {
	req, err := c.newRequest(ctx, target)
	if err != nil {
		return nil, time.Time{}, err
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, time.Time{}, err
	}
	defer drainAndClose(resp.Body)
	if err := c.statusOK(resp); err != nil {
		return nil, time.Time{}, err
	}
	body, err := readLimited(resp.Body, limit)
	if err != nil {
		return nil, time.Time{}, err
	}
	serverDate, _ := http.ParseTime(resp.Header.Get("Date"))
	return body, serverDate, nil
}

func (p ConfirmedHistoryPage) String() string {
	return fmt.Sprintf("entries=%d tip=%d", len(p.Entries), p.Tip)
}
