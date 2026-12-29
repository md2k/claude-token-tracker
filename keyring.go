package main

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"sync"
)

// A key that comes from apiKeyHelper is not in the status line's environment.
// key-tap hands it over instead, filed under the Claude Code process that ran
// the helper: the status line of the same instance names that process.

type keyMessage struct {
	PID   int    `json:"claude_pid"`
	Base  string `json:"base_url"`
	Proxy string `json:"proxy,omitempty"`
	Key   string `json:"key"`
}

type keyring struct {
	mu    sync.Mutex
	byPID map[int]keyMessage
}

func (k *keyring) put(m keyMessage) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.byPID == nil {
		k.byPID = map[int]keyMessage{}
	}
	k.byPID[m.PID] = m
}

// get returns the key of one instance, only for the gateway it was handed over
// for: a process id that was reused must never send a key somewhere else.
func (k *keyring) get(pid int, base string) (keyMessage, bool) {
	k.mu.Lock()
	defer k.mu.Unlock()
	m, ok := k.byPID[pid]
	if !ok || strings.TrimRight(m.Base, "/") != strings.TrimRight(base, "/") {
		return keyMessage{}, false
	}
	return m, true
}

// prune forgets instances that have ended and returns how many are left.
func (k *keyring) prune(alive func(int) bool) int {
	k.mu.Lock()
	defer k.mu.Unlock()
	for pid := range k.byPID {
		if !alive(pid) {
			delete(k.byPID, pid)
		}
	}
	return len(k.byPID)
}

// keyHandler is served on the private socket only.
func keyHandler(w http.ResponseWriter, r *http.Request) {
	daemon.updateLastRequest()
	if r.Method != http.MethodPost {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	var m keyMessage
	if err := json.NewDecoder(io.LimitReader(r.Body, 64<<10)).Decode(&m); err != nil ||
		m.PID <= 1 || m.Key == "" || !isGatewayBase(m.Base) {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	daemon.keys.prune(processAlive)
	daemon.keys.put(m)
	w.WriteHeader(http.StatusNoContent)
}
