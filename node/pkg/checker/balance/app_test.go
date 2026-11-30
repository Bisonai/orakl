//nolint:all
package balance

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"bisonai.com/orakl/node/pkg/testutil/testenv"
	"github.com/kaiachain/kaia/common"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const testAddress = "0x2138824ef8741add09E8680F968e1d5D0AC155E0"

type rpcRequest struct {
	ID     json.RawMessage `json:"id"`
	Method string          `json:"method"`
	Params []any           `json:"params"`
}

// newFakeRPC serves a minimal JSON-RPC endpoint that answers kaia_getBalance
// with the given hex wei value and records the params of each balance call.
// The returned func snapshots the recorded calls.
func newFakeRPC(t *testing.T, weiHex string) (*httptest.Server, func() []rpcRequest) {
	t.Helper()
	var (
		mu    sync.Mutex
		calls []rpcRequest
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req rpcRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		resp := map[string]any{"jsonrpc": "2.0", "id": req.ID}
		if req.Method == "kaia_getBalance" {
			mu.Lock()
			calls = append(calls, req)
			mu.Unlock()
			resp["result"] = weiHex
		} else {
			resp["error"] = map[string]any{"code": -32601, "message": "method not found: " + req.Method}
		}
		_ = json.NewEncoder(w).Encode(resp)
	}))
	t.Cleanup(srv.Close)
	return srv, func() []rpcRequest {
		mu.Lock()
		defer mu.Unlock()
		return append([]rpcRequest(nil), calls...)
	}
}

// useClient points the package-level client at url and restores it afterwards.
func useClient(t *testing.T, url string) {
	t.Helper()
	prev := kaiaClient
	t.Cleanup(func() {
		if kaiaClient != nil && kaiaClient != prev {
			kaiaClient.Close()
		}
		kaiaClient = prev
	})
	require.NoError(t, setClient(url))
}

func TestGetBalance(t *testing.T) {
	tests := []struct {
		name   string
		weiHex string
		want   float64
	}{
		{"zero", "0x0", 0},
		{"50 KAIA", "0x2b5e3af16b1880000", 50},  // 50 * 1e18
		{"1.5 KAIA", "0x14d1120d7b160000", 1.5}, // 1.5 * 1e18
		{"1 wei", "0x1", 1e-18},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv, calls := newFakeRPC(t, tt.weiHex)
			useClient(t, srv.URL)

			balance, err := getBalance(context.Background(), common.HexToAddress(testAddress))
			require.NoError(t, err)
			assert.Equal(t, tt.want, balance)

			got := calls()
			require.Len(t, got, 1)
			params := got[0].Params
			require.Len(t, params, 2)
			addr, ok := params[0].(string)
			require.True(t, ok, "address param not a string: %#v", params[0])
			assert.True(t, strings.EqualFold(testAddress, addr))
			assert.Equal(t, "latest", params[1])
		})
	}
}

func TestGetBalanceRPCError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req rpcRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"jsonrpc": "2.0",
			"id":      req.ID,
			"error":   map[string]any{"code": -32000, "message": "boom"},
		})
	}))
	t.Cleanup(srv.Close)
	useClient(t, srv.URL)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, err := getBalance(ctx, common.HexToAddress(testAddress))
	assert.ErrorContains(t, err, "boom")
}

// TestGetBalanceLive is a smoke test against a real Kaia RPC endpoint: it only
// checks that a balance read succeeds, never a specific (mutable) balance.
func TestGetBalanceLive(t *testing.T) {
	testenv.Env(t, "JSON_RPC_URL")
	useClient(t, os.Getenv("JSON_RPC_URL"))

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	_, err := getBalance(ctx, common.HexToAddress(testAddress))
	require.NoError(t, err)
}
