package main

import (
	"fmt"
	"net"
	"net/http"
	"os"
	"strings"
	"time"
)

// Gateway keys reach the daemon only through a unix socket that no other user
// can open. The TCP port is open to anything on the machine, and whatever holds
// it when the daemon is down would receive what is sent to it.

// socketPath puts the socket beside the PID file.
func socketPath(pidFile string) string {
	return strings.TrimSuffix(pidFile, ".pid") + ".sock"
}

// listenSocket opens the private socket. A socket file left behind by a daemon
// that died is replaced; one that still answers is left alone.
func listenSocket(path string) (net.Listener, error) {
	if info, err := os.Lstat(path); err == nil {
		if info.Mode()&os.ModeSocket == 0 {
			return nil, fmt.Errorf("%s exists and is not a socket", path)
		}
		if conn, err := net.DialTimeout("unix", path, time.Second); err == nil {
			conn.Close()
			return nil, fmt.Errorf("%s is in use", path)
		}
		if err := os.Remove(path); err != nil {
			return nil, err
		}
	}
	listener, err := net.Listen("unix", path)
	if err != nil {
		return nil, err
	}
	if err := os.Chmod(path, 0o600); err != nil {
		listener.Close()
		return nil, err
	}
	return listener, nil
}

func socketHandler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/tokens", func(w http.ResponseWriter, r *http.Request) {
		serveTokens(w, r, true)
	})
	mux.HandleFunc("/key", keyHandler)
	return mux
}
