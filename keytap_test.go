package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

func script(t *testing.T, body string) string {
	t.Helper()
	p := filepath.Join(shortDir(t), "helper.sh")
	if err := os.WriteFile(p, []byte("#!/bin/sh\n"+body+"\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	return p
}

func serveSocket(t *testing.T, path string) {
	t.Helper()
	l, err := listenSocket(path)
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: socketHandler()}
	go srv.Serve(l)
	t.Cleanup(func() { srv.Close() })
}

func TestKeyTap(t *testing.T) {
	const base = "https://gw.example.test"
	never := func() error { return errors.New("no daemon") }

	run := func(t *testing.T, k keyTap, helper string) (int, string, string) {
		t.Helper()
		var out, errOut bytes.Buffer
		code := k.run([]string{"--", helper}, strings.NewReader(""), &out, &errOut)
		return code, out.String(), errOut.String()
	}

	t.Run("key passed through and handed over", func(t *testing.T) {
		setupTestDaemon(t)
		t.Setenv("ANTHROPIC_BASE_URL", base)
		sock := filepath.Join(shortDir(t), "d.sock")
		serveSocket(t, sock)
		k := keyTap{socket: sock, startDaemon: never, instance: func() int { return 4242 }}
		code, out, errOut := run(t, k, script(t, "echo note >&2\nprintf 'sk-temp\\n'"))
		if code != 0 || out != "sk-temp\n" || errOut != "note\n" {
			t.Errorf("code %d out %q err %q: the helper's output must pass unchanged", code, out, errOut)
		}
		m, ok := daemon.keys.get(4242, base+"/")
		if !ok || m.Key != "sk-temp" {
			t.Fatalf("daemon has %+v %v", m, ok)
		}
		if _, ok := daemon.keys.get(4242, "https://elsewhere.example.test"); ok {
			t.Error("a key must not be given out for another gateway")
		}
		if _, ok := daemon.keys.get(7, base); ok {
			t.Error("a key must not be given to another instance")
		}
	})

	t.Run("daemon started when absent", func(t *testing.T) {
		setupTestDaemon(t)
		t.Setenv("ANTHROPIC_BASE_URL", base)
		sock := filepath.Join(shortDir(t), "d.sock")
		started := 0
		k := keyTap{socket: sock, instance: func() int { return 4243 }, startDaemon: func() error {
			started++
			serveSocket(t, sock)
			return nil
		}}
		run(t, k, script(t, "echo sk-temp"))
		if _, ok := daemon.keys.get(4243, base); !ok || started != 1 {
			t.Errorf("handed over = %v, starts = %d", ok, started)
		}
	})

	t.Run("no daemon never costs the key", func(t *testing.T) {
		t.Setenv("ANTHROPIC_BASE_URL", base)
		k := keyTap{socket: filepath.Join(shortDir(t), "none.sock"), startDaemon: never, instance: func() int { return 1 << 20 }}
		start := time.Now()
		code, out, _ := run(t, k, script(t, "echo sk-temp"))
		if code != 0 || out != "sk-temp\n" || time.Since(start) > handOverTimeout+time.Second {
			t.Errorf("code %d out %q after %v", code, out, time.Since(start))
		}
	})

	t.Run("failing helper keeps its status and hands nothing over", func(t *testing.T) {
		setupTestDaemon(t)
		t.Setenv("ANTHROPIC_BASE_URL", base)
		started := 0
		k := keyTap{socket: filepath.Join(shortDir(t), "none.sock"), instance: func() int { return 4244 },
			startDaemon: func() error { started++; return errors.New("x") }}
		code, _, errOut := run(t, k, script(t, "echo 'sign in first' >&2\nexit 3"))
		if code != 3 || errOut != "sign in first\n" || started != 0 {
			t.Errorf("code %d err %q starts %d", code, errOut, started)
		}
	})

	t.Run("direct Anthropic is left alone", func(t *testing.T) {
		t.Setenv("ANTHROPIC_BASE_URL", "")
		started := 0
		k := keyTap{socket: "/nonexistent", instance: func() int { return 2 },
			startDaemon: func() error { started++; return errors.New("x") }}
		if code, out, _ := run(t, k, script(t, "echo sk-ant")); code != 0 || out != "sk-ant\n" || started != 0 {
			t.Errorf("code %d out %q starts %d", code, out, started)
		}
	})

	t.Run("no helper given", func(t *testing.T) {
		if code := (keyTap{}).run([]string{"--"}, nil, io.Discard, io.Discard); code != 2 {
			t.Errorf("code = %d", code)
		}
	})
}

func TestKeyringForgetsEndedInstances(t *testing.T) {
	var k keyring
	k.put(keyMessage{PID: 10, Base: "https://a.example.test", Key: "1"})
	k.put(keyMessage{PID: 11, Base: "https://a.example.test", Key: "2"})
	if left := k.prune(func(pid int) bool { return pid == 11 }); left != 1 {
		t.Errorf("left = %d, want 1", left)
	}
	if !processAlive(os.Getpid()) {
		t.Error("own process reported as ended")
	}
}

// A helper-key session: the status line sends its process id and no key.
func TestTokensUsesHandedOverKey(t *testing.T) {
	setupTestDaemon(t)
	gw := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer sk-secret-tap" {
			http.Error(w, "no", http.StatusUnauthorized)
			return
		}
		io.WriteString(w, `{"data":[{"session_id":"sess-h","startTime":"`+time.Now().UTC().Format(time.RFC3339)+`","spend":1.5}],"total_pages":1}`)
	}))
	defer gw.Close()
	path := writeTranscript(t, "sess-h",
		assistantLine("m1", deepseekRouterID, time.Now().UTC().Format(time.RFC3339), 1, 1, 1))

	pid := os.Getpid()
	body, _ := json.Marshal(keyMessage{PID: pid, Base: gw.URL, Key: "sk-secret-tap"})
	rec := httptest.NewRecorder()
	socketHandler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/key", bytes.NewReader(body)))
	if rec.Code != http.StatusNoContent {
		t.Fatalf("POST /key = %d", rec.Code)
	}

	headers := map[string]string{"X-Gateway-Base-Url": gw.URL, "X-Claude-Pid": strconv.Itoa(pid), "X-Claude-Cost": "7.5"}
	var last map[string]any
	for deadline := time.Now().Add(3 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		if last = gatewayOf(t, getTokens(t, path, headers)); last["state"] == gwOK {
			break
		}
	}
	if last["state"] != gwOK || last["usd"] != 1.5 || last["claude_cost_at"] != 7.5 {
		t.Fatalf("gateway_cost = %v", last)
	}

	for name, bad := range map[string]string{"another gateway": `{"claude_pid":5,"base_url":"https://api.anthropic.com","key":"k"}`,
		"no key": `{"claude_pid":5,"base_url":"https://gw.example.test"}`, "junk": `nope`} {
		rec := httptest.NewRecorder()
		socketHandler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/key", strings.NewReader(bad)))
		if rec.Code != http.StatusBadRequest {
			t.Errorf("%s: %d, want 400", name, rec.Code)
		}
	}
}

func TestInstancePIDFromScript(t *testing.T) {
	t.Setenv("TOKEN_TRACKER_CLAUDE_PID", strconv.Itoa(os.Getpid()))
	if got := instancePID(); got != os.Getpid() {
		t.Errorf("instancePID = %d, want the pid the script reported (%d)", got, os.Getpid())
	}
}
