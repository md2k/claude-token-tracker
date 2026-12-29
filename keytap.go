package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// "token-tracker key-tap -- <helper>" stands in front of an apiKeyHelper. Claude
// Code gets exactly what the helper printed; the daemon gets a copy of the key.
// The helper runs only when Claude Code asks for it, never on the tracker's own.
// Whatever goes wrong on the daemon side, the helper's result is passed on.

const handOverTimeout = 1500 * time.Millisecond

type keyTap struct {
	socket      string
	startDaemon func() error
	instance    func() int
}

func defaultKeyTap() keyTap {
	home, _ := os.UserHomeDir()
	return keyTap{
		socket:      socketPath(filepath.Join(home, ".claude", "token-tracker.pid")),
		startDaemon: startDaemon,
		instance:    instancePID,
	}
}

func (k keyTap) run(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	if len(args) > 0 && args[0] == "--" {
		args = args[1:]
	}
	if len(args) == 0 {
		fmt.Fprintln(stderr, "usage: token-tracker key-tap -- <helper> [args...]")
		return 2
	}
	var out bytes.Buffer
	cmd := exec.Command(args[0], args[1:]...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = stdin, &out, stderr
	err := cmd.Run()
	key := strings.TrimSpace(out.String())
	stdout.Write(out.Bytes())

	if err != nil {
		var exit *exec.ExitError
		if errors.As(err, &exit) && exit.ExitCode() >= 0 {
			return exit.ExitCode()
		}
		fmt.Fprintln(stderr, "token-tracker key-tap:", err)
		return 127
	}
	k.handOver(key)
	return 0
}

func (k keyTap) handOver(key string) {
	base := os.Getenv("ANTHROPIC_BASE_URL")
	if key == "" || strings.ContainsAny(key, "\r\n") || !isGatewayBase(base) {
		return
	}
	body, err := json.Marshal(keyMessage{PID: k.instance(), Base: base, Proxy: proxyFromEnv(base), Key: key})
	if err != nil {
		return
	}
	deadline := time.Now().Add(handOverTimeout)
	if k.post(body, deadline) == nil {
		return
	}
	if k.startDaemon() != nil {
		return
	}
	for time.Now().Before(deadline) {
		time.Sleep(50 * time.Millisecond)
		if k.post(body, deadline) == nil {
			return
		}
	}
}

func (k keyTap) post(body []byte, deadline time.Time) error {
	client := &http.Client{Transport: &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "unix", k.socket)
		},
		DisableKeepAlives: true,
	}}
	ctx, cancel := context.WithDeadline(context.Background(), deadline)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://daemon/key", bytes.NewReader(body))
	if err != nil {
		return err
	}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent {
		return fmt.Errorf("daemon answered %d", resp.StatusCode)
	}
	return nil
}

// startDaemon starts it the way the status line does, with a clean environment.
func startDaemon() error {
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	cmd := exec.Command(exe, "--timeout", "5m", "--log-level", "silent")
	cmd.Env = []string{}
	for _, name := range []string{"HOME", "PATH", "SSL_CERT_FILE", "SSL_CERT_DIR"} {
		if v := os.Getenv(name); v != "" {
			cmd.Env = append(cmd.Env, name+"="+v)
		}
	}
	detach(cmd) // no stdin, stdout or stderr: Claude Code must not wait on the daemon
	if err := cmd.Start(); err != nil {
		return err
	}
	return cmd.Process.Release()
}

func proxyFromEnv(base string) string {
	req, err := http.NewRequest(http.MethodGet, base, nil)
	if err != nil {
		return ""
	}
	if u, err := http.ProxyFromEnvironment(req); err == nil && u != nil {
		return u.String()
	}
	return ""
}

// instancePID is the Claude Code process that ran the helper: the nearest
// ancestor that is not a shell, since the helper command goes through one.
func instancePID() int {
	pid := os.Getppid()
	// key-tap.sh says who called it; the walk below then starts from there, in
	// case the helper command went through a shell of its own.
	if n, err := strconv.Atoi(os.Getenv("TOKEN_TRACKER_CLAUDE_PID")); err == nil && n > 1 {
		pid = n
	}
	for i := 0; i < 4; i++ {
		out, err := exec.Command("ps", "-o", "ppid=,comm=", "-p", strconv.Itoa(pid)).Output()
		if err != nil {
			return pid
		}
		parent, name, _ := strings.Cut(strings.TrimSpace(string(out)), " ")
		next, err := strconv.Atoi(parent)
		if err != nil || !isShell(strings.TrimSpace(name)) {
			return pid
		}
		pid = next
	}
	return pid
}

func isShell(command string) bool {
	switch strings.TrimPrefix(filepath.Base(command), "-") {
	case "sh", "bash", "zsh", "dash", "fish", "ksh":
		return true
	}
	return false
}
