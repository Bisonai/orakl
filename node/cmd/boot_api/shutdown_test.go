package main

import (
	"bufio"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"bisonai.com/orakl/node/pkg/boot/utils/peerstore"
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
