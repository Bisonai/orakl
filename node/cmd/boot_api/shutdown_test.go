package main

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"bisonai.com/orakl/node/pkg/boot/utils/peerstore"
	libp2pSetup "bisonai.com/orakl/node/pkg/libp2p/setup"
	libp2pUtils "bisonai.com/orakl/node/pkg/libp2p/utils"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const runMainEnv = "BOOT_API_TEST_RUN_MAIN"

// TestMain lets the test binary run as the boot API itself, to signal it.
func TestMain(m *testing.M) {
	if os.Getenv(runMainEnv) != "" {
		os.Args = os.Args[:1]
		main()
		os.Exit(0)
	}
	os.Exit(m.Run())
}

type server struct {
	cmd    *exec.Cmd
	addr   string
	db     string
	exited chan error
}

func startServer(t *testing.T) *server {
	t.Helper()
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	require.NoError(t, err)
	addr := ln.Addr().String()
	_, port, _ := net.SplitHostPort(addr)
	require.NoError(t, ln.Close())

	s := &server{
		cmd:    exec.Command(os.Args[0]),
		addr:   addr,
		db:     filepath.Join(t.TempDir(), "boot.db"),
		exited: make(chan error, 1),
	}
	s.cmd.Env = append(os.Environ(), runMainEnv+"=1", "BOOT_API_PORT="+port, peerstore.EnvPath+"="+s.db)
	require.NoError(t, s.cmd.Start())
	go func() { s.exited <- s.cmd.Wait() }()
	t.Cleanup(func() { _ = s.cmd.Process.Kill() })

	require.Eventually(t, func() bool {
		resp, err := http.Get(fmt.Sprintf("http://%s/api/v1/", addr))
		if err != nil {
			return false
		}
		_ = resp.Body.Close()
		return resp.StatusCode == http.StatusOK
	}, 20*time.Second, 50*time.Millisecond, "server did not start")
	return s
}

func TestSigtermClosesStore(t *testing.T) {
	s := startServer(t)
	require.FileExists(t, s.db+"-wal")

	require.NoError(t, s.cmd.Process.Signal(syscall.SIGTERM))
	select {
	case err := <-s.exited:
		require.NoError(t, err, "expected exit code 0")
	case <-time.After(20 * time.Second):
		t.Fatal("still running after SIGTERM")
	}
	// SQLite removes the WAL files when the last connection closes cleanly
	assert.FileExists(t, s.db)
	assert.NoFileExists(t, s.db+"-wal")
	assert.NoFileExists(t, s.db+"-shm")
}

func TestSecondSignalEndsAtOnce(t *testing.T) {
	s := startServer(t)

	// a request without its body holds the graceful shutdown up; the 100
	// Continue reply shows that the server is waiting for it
	c, err := net.Dial("tcp4", s.addr)
	require.NoError(t, err)
	defer func() { _ = c.Close() }()
	_, err = c.Write([]byte("POST /api/v1/peer/sync HTTP/1.1\r\nHost: localhost\r\nContent-Length: 10\r\nExpect: 100-continue\r\n\r\n"))
	require.NoError(t, err)
	require.NoError(t, c.SetReadDeadline(time.Now().Add(10*time.Second)))
	reply, err := bufio.NewReader(c).ReadString('\n')
	require.NoError(t, err)
	require.Contains(t, reply, "100")

	require.NoError(t, s.cmd.Process.Signal(syscall.SIGTERM))
	select {
	case err := <-s.exited:
		t.Fatalf("exited with a request open: %v", err)
	case <-time.After(time.Second):
	}

	require.NoError(t, s.cmd.Process.Signal(syscall.SIGTERM))
	select {
	case err := <-s.exited:
		assert.Error(t, err)
	case <-time.After(3 * time.Second):
		t.Fatal("still running after the second signal")
	}
}

// A sync already running at SIGTERM is finished, not aborted.
func TestSigtermFinishesRunningSync(t *testing.T) {
	s := startServer(t)

	h, err := libp2pSetup.NewHost(context.Background())
	require.NoError(t, err)
	defer func() { _ = h.Close() }()
	hostURL, err := libp2pUtils.ExtractConnectionUrl(h)
	require.NoError(t, err)
	target := strings.Split(hostURL, "/")

	// a proxy that makes the liveness check wait until released
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	require.NoError(t, err)
	defer func() { _ = ln.Close() }()
	accepted, release := make(chan struct{}), make(chan struct{})
	go func() {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		defer func() { _ = c.Close() }()
		close(accepted)
		<-release
		up, err := net.Dial("tcp4", net.JoinHostPort(target[2], target[4]))
		if err != nil {
			return
		}
		defer func() { _ = up.Close() }()
		go func() { _, _ = io.Copy(up, c) }()
		_, _ = io.Copy(c, up)
	}()
	_, port, _ := net.SplitHostPort(ln.Addr().String())
	url := "/ip4/127.0.0.1/tcp/" + port + "/p2p/" + h.ID().String()

	type result struct {
		status int
		body   string
		err    error
	}
	synced := make(chan result, 1)
	go func() {
		resp, err := http.Post(fmt.Sprintf("http://%s/api/v1/peer/sync", s.addr), "application/json",
			strings.NewReader(fmt.Sprintf(`{"url":%q}`, url)))
		if err != nil {
			synced <- result{err: err}
			return
		}
		defer func() { _ = resp.Body.Close() }()
		body, err := io.ReadAll(resp.Body)
		synced <- result{resp.StatusCode, string(body), err}
	}()

	<-accepted
	require.NoError(t, s.cmd.Process.Signal(syscall.SIGTERM))
	time.Sleep(500 * time.Millisecond) // shutdown under way
	close(release)

	got := <-synced
	require.NoError(t, got.err)
	assert.Equal(t, http.StatusOK, got.status, got.body)
	select {
	case err := <-s.exited:
		require.NoError(t, err)
	case <-time.After(20 * time.Second):
		t.Fatal("still running after SIGTERM")
	}

	store, err := peerstore.Open(context.Background(), s.db)
	require.NoError(t, err)
	defer func() { _ = store.Close() }()
	peers, err := store.List(context.Background())
	require.NoError(t, err)
	require.Len(t, peers, 1)
	assert.Equal(t, url, peers[0].Url)
}
