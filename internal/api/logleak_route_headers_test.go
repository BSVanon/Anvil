package api

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/BSVanon/Anvil/internal/testlog"
	"github.com/libsv/go-p2p/chaincfg/chainhash"
	"github.com/stretchr/testify/require"
	"github.com/syndtr/goleveldb/leveldb"
)

type logLeakHeaderStore struct {
	headerStore
	byHash, byHeight, byRange int
	indexErr, readErr         error
	damage                    bool
}

func (s *logLeakHeaderStore) HeightForHash(hash *chainhash.Hash) (uint32, error) {
	s.byHash++
	if s.indexErr != nil {
		return 0, s.indexErr
	}
	return s.headerStore.HeightForHash(hash)
}

func (s *logLeakHeaderStore) HeaderAtHeight(height uint32) ([]byte, error) {
	s.byHeight++
	if s.damage {
		return []byte{0}, nil
	}
	if s.readErr != nil {
		return nil, s.readErr
	}
	return s.headerStore.HeaderAtHeight(height)
}

func (s *logLeakHeaderStore) RangeHeadersTruncated(height, count uint32) ([][]byte, uint32, error) {
	s.byRange++
	if s.readErr != nil {
		return nil, 0, s.readErr
	}
	return s.headerStore.RangeHeadersTruncated(height, count)
}

func logLeakHeaderByHeightPath(route string) logLeakPathFixture {
	return func(t *testing.T, srv *Server, s *testlog.Sentinels, variant string) (logLeakPathCase, *int) {
		h := &logLeakHeaderStore{headerStore: srv.headerStore}
		srv.headerStore = h
		legacy := strings.Contains(route, "Hex")
		target := func(height string) string {
			if legacy {
				return route + "?height=" + height
			}
			return route + "/" + height
		}
		tc := logLeakPathCase{target: target("0"), status: 200, calls: 1}
		tc.check = func(t *testing.T, w *httptest.ResponseRecorder) {
			hash, err := h.HashAtHeight(0)
			require.NoError(t, err)
			require.Contains(t, w.Body.String(), hash.String())
		}
		message := ""
		switch variant {
		case "bad height":
			tc.target, tc.status, tc.calls = target(s.Path), 400, 0
			message = "Invalid height parameter"
			if legacy {
				message = "height must be a non-negative integer"
			}
		case "missing":
			h.readErr = leveldb.ErrNotFound
			tc.status, message = 404, "Header not found"
			if legacy {
				message = "no header at height"
			}
		case "helper error":
			h.readErr = errors.New(s.Upstream)
			tc.status, message = 500, "header store read failed"
		case "decode":
			h.damage = true
			tc.status, message = 500, "header decode failed"
		}
		if message != "" {
			tc.check = nil
			tc.wantJSON = logLeakErrorJSON(message)
			if legacy {
				tc.wantJSON = fmt.Sprintf(`{"status":"error","error":%q}`, message)
			}
		}
		return tc, &h.byHeight
	}
}

func logLeakHeaderByHashPath(route string) logLeakPathFixture {
	return func(t *testing.T, srv *Server, s *testlog.Sentinels, variant string) (logLeakPathCase, *int) {
		h := &logLeakHeaderStore{headerStore: srv.headerStore}
		srv.headerStore = h
		genesis, err := h.HashAtHeight(0)
		require.NoError(t, err)
		s.TxID = genesis.String()
		legacy := strings.Contains(route, "Hex")
		target := func(hash string) string {
			if legacy {
				return route + "?hash=" + hash
			}
			return route + "/" + hash
		}
		tc := logLeakPathCase{target: target(s.TxID), status: 200, calls: 1,
			check: func(t *testing.T, w *httptest.ResponseRecorder) {
				require.Equal(t, 1, h.byHeight)
				require.Contains(t, w.Body.String(), s.TxID)
			}}
		switch variant {
		case "bad hash":
			tc.status, tc.calls, tc.target = 400, 0, target(s.Path)
			tc.wantJSON = logLeakErrorJSON("Invalid hash parameter")
			if legacy {
				tc.wantJSON = `{"status":"error","code":"ERR_INVALID_PARAMS","description":"hash must be 64 hex characters","error":"hash must be 64 hex characters"}`
			}
		case "missing":
			h.indexErr = leveldb.ErrNotFound
			tc.status, tc.wantJSON = 404, logLeakErrorJSON("Header not found")
			if legacy {
				tc.status, tc.wantJSON = 200, `{"status":"success"}`
			}
		case "helper error":
			h.indexErr = errors.New(s.Upstream)
			tc.status, tc.wantJSON = 500, logLeakErrorJSON("header store read failed")
			if legacy {
				tc.wantJSON = `{"status":"error","code":"ERR_INTERNAL","description":"An internal error has occurred.","error":"header store read failed"}`
			}
		case "decode":
			h.damage = true
			tc.status, tc.wantJSON = 500, logLeakErrorJSON("header decode failed")
			if legacy {
				tc.wantJSON = `{"status":"error","code":"ERR_INTERNAL","description":"An internal error has occurred.","error":"header store read failed"}`
			}
		}
		if variant != "success" {
			tc.check = nil
		}
		return tc, &h.byHash
	}
}

func logLeakHeaderRangePath(route string) logLeakPathFixture {
	return func(t *testing.T, srv *Server, s *testlog.Sentinels, variant string) (logLeakPathCase, *int) {
		h := &logLeakHeaderStore{headerStore: srv.headerStore}
		srv.headerStore = h
		legacy := route == "/getHeaders"
		tc := logLeakPathCase{target: route + "?height=0&count=1", status: 200, calls: 1,
			check: func(t *testing.T, w *httptest.ResponseRecorder) {
				raw, err := h.headerStore.HeaderAtHeight(0)
				require.NoError(t, err)
				if legacy {
					want := fmt.Sprintf(`{"status":"success","value":"%x"}`, raw)
					require.True(t, json.Valid(w.Body.Bytes()))
					requireLogLeakJSONEq(t, want, w.Body.String())
				} else {
					require.True(t, bytes.Equal(raw, w.Body.Bytes()))
					require.Equal(t, "application/octet-stream", w.Result().Header.Get("Content-Type"))
				}
			}}
		switch variant {
		case "helper error":
			h.readErr = errors.New(s.Upstream)
			tc.status, tc.wantJSON = 500, logLeakErrorJSON("header read failed")
			if legacy {
				tc.wantJSON = `{"status":"error","code":"ERR_INTERNAL","description":"An internal error has occurred.","error":"header store read failed"}`
			}
		case "missing params", "bad height", "bad count", "zero count":
			query, message := "", "missing parameter: height or count"
			switch variant {
			case "bad height":
				query, message = "?height="+s.Query+"&count=1", "invalid parameter: height"
			case "bad count":
				query, message = "?height=0&count="+s.Query, "invalid parameter: count"
			case "zero count":
				query, message = "?height=0&count=0", "count must be >= 1"
			}
			tc.target, tc.status, tc.calls = route+query, 400, 0
			tc.wantJSON = logLeakErrorJSON(message)
			if legacy {
				switch variant {
				case "missing params", "bad height":
					message = "height must be a non-negative integer"
				default:
					message = "count must be a positive integer"
				}
				tc.wantJSON = fmt.Sprintf(`{"status":"error","error":%q}`, message)
			}
		}
		if variant != "success" {
			tc.check = nil
		}
		return tc, &h.byRange
	}
}
