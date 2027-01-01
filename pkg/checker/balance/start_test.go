package balance

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"nhooyr.io/websocket"
)

// Every restart dials again, so a stopped checker must close its client.
func TestStartClosesClient(t *testing.T) {
	opened, closed := make(chan struct{}), make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
		if err != nil {
			return
		}
		defer func() { _ = conn.CloseNow() }()
		close(opened)
		_, _, _ = conn.Read(r.Context())
		close(closed)
	}))
	t.Cleanup(srv.Close)
	t.Setenv("JSON_RPC_URL", "ws"+strings.TrimPrefix(srv.URL, "http"))
	t.Setenv(EnvWallets, testAddress+":1")

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- Start(ctx) }()
	wait := func(ch <-chan struct{}, what string) {
		t.Helper()
		select {
		case <-ch:
		case <-time.After(5 * time.Second):
			t.Fatal(what)
		}
	}
	wait(opened, "no connection")
	cancel()
	require.NoError(t, <-done)
	wait(closed, "client left open")
}
