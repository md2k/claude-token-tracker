package main

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"testing"
	"time"
)

// shortDir keeps socket paths under the ~104 byte limit, which t.TempDir breaks on macOS.
func shortDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "tt")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	return dir
}

func TestSocketPath(t *testing.T) {
	if got := socketPath("/h/.claude/token-tracker.pid"); got != "/h/.claude/token-tracker.sock" {
		t.Errorf("socketPath = %q", got)
	}
}

func TestListenSocket(t *testing.T) {
	path := filepath.Join(shortDir(t), "d.sock")

	first, err := listenSocket(path)
	if err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Errorf("socket permissions = %o, want 600", perm)
	}
	go func() {
		for {
			c, err := first.Accept()
			if err != nil {
				return
			}
			c.Close()
		}
	}()
	if second, err := listenSocket(path); err == nil {
		second.Close()
		t.Fatal("took over a socket that still answers")
	}

	// A daemon that died leaves its socket file behind.
	first.(*net.UnixListener).SetUnlinkOnClose(false)
	first.Close()
	again, err := listenSocket(path)
	if err != nil {
		t.Fatalf("stale socket not replaced: %v", err)
	}
	again.Close()

	plain := filepath.Join(shortDir(t), "file")
	if err := os.WriteFile(plain, []byte("keep me"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := listenSocket(plain); err == nil {
		t.Fatal("replaced a file that is not a socket")
	}
	if b, _ := os.ReadFile(plain); string(b) != "keep me" {
		t.Error("the file was damaged")
	}
}

func TestKeyOnlyOverTheSocket(t *testing.T) {
	setupTestDaemon(t)
	gw := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `{"data":[{"session_id":"sess-s","startTime":"`+time.Now().UTC().Format(time.RFC3339)+`","spend":0.5}],"total_pages":1}`)
	}))
	defer gw.Close()
	path := writeTranscript(t, "sess-s",
		assistantLine("m1", deepseekRouterID, time.Now().UTC().Format(time.RFC3339), 1, 1, 1))

	sock := filepath.Join(shortDir(t), "d.sock")
	listener, err := listenSocket(sock)
	if err != nil {
		t.Fatal(err)
	}
	server := &http.Server{Handler: socketHandler()}
	go server.Serve(listener)
	defer server.Close()
	client := &http.Client{Transport: &http.Transport{
		DialContext: func(context.Context, string, string) (net.Conn, error) { return net.Dial("unix", sock) },
	}}
	viaSocket := func() {
		req, _ := http.NewRequest(http.MethodGet, "http://daemon/tokens?path="+path, nil)
		req.Header.Set("X-Gateway-Base-Url", gw.URL)
		req.Header.Set("X-Gateway-Key", "sk-secret")
		resp, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
	}
	headers := map[string]string{"X-Gateway-Base-Url": gw.URL, "X-Gateway-Key": "sk-secret"}
	viaPort := func(h map[string]string) map[string]any {
		req := httptest.NewRequest(http.MethodGet, "/tokens?path="+path, nil)
		for k, v := range h {
			req.Header.Set(k, v)
		}
		rec := httptest.NewRecorder()
		tokensHandler(rec, req)
		return decodeReply(t, rec)
	}

	if got := gatewayOf(t, viaPort(headers))["state"]; got != gwNone {
		t.Fatalf("headers on the local port were used: state = %v", got)
	}
	viaSocket()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) && gatewayOf(t, viaPort(nil))["state"] != gwOK {
		time.Sleep(20 * time.Millisecond)
	}
	// A request over the port (the keepalive hook) must not wipe what the socket set up.
	if c := gatewayOf(t, viaPort(nil)); c["state"] != gwOK || c["usd"] != 0.5 {
		t.Errorf("after a plain request on the port: %v", c)
	}
}

// Several status lines start a daemon at the same moment. The one that survives
// must be the one that serves the private socket.
func TestSimultaneousStarts(t *testing.T) {
	if testing.Short() {
		t.Skip("builds and runs the daemon")
	}
	dir := shortDir(t)
	bin := filepath.Join(dir, "tt")
	if out, err := exec.Command("go", "build", "-o", bin, ".").CombinedOutput(); err != nil {
		t.Fatalf("build: %v\n%s", err, out)
	}
	for round := 0; round < 5; round++ {
		free, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		port := strconv.Itoa(free.Addr().(*net.TCPAddr).Port)
		free.Close()
		pid := filepath.Join(dir, "d"+strconv.Itoa(round)+".pid")

		var procs []*exec.Cmd
		for i := 0; i < 8; i++ {
			c := exec.Command(bin, "--port", port, "--pid-file", pid, "--idle-timeout", "1m", "--log-level", "silent")
			if err := c.Start(); err != nil {
				t.Fatal(err)
			}
			procs = append(procs, c)
		}
		// Every loser exits; only then is it settled who serves the socket. A fixed
		// wait was too short for the first start of a freshly built binary.
		exited := make(chan struct{}, len(procs))
		for _, c := range procs {
			go func() { c.Wait(); exited <- struct{}{} }()
		}
		for i := 0; i < len(procs)-1; i++ {
			select {
			case <-exited:
			case <-time.After(30 * time.Second):
				t.Fatal("more than one daemon stayed running")
			}
		}
		var conn net.Conn
		for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(20 * time.Millisecond) {
			if conn, err = net.DialTimeout("unix", socketPath(pid), time.Second); err == nil || time.Now().After(deadline) {
				break
			}
		}
		if err != nil {
			t.Errorf("round %d: socket not served: %v", round, err)
		} else {
			conn.Close()
		}
		for _, c := range procs {
			c.Process.Kill()
		}
		<-exited
	}
}
