package main

import (
	"encoding/json"
	"errors"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// A session can run for weeks. Reading all of its spend rows on every lookup
// grows without limit, so the total up to a checkpoint is saved and only rows
// that started after it are asked for again.

const (
	// A row appears after its request ends, filed under the time it started.
	// Rows younger than this are read again each time instead of being saved.
	spendOverlap = 15 * time.Minute
	// History without a checkpoint is walked in steps this long, each saved, so
	// a first count of an old session stays within the gateway's time limit and
	// carries on where it stopped.
	spendStep = 24 * time.Hour

	spendStateMaxAge = 90 * 24 * time.Hour
)

// checkpoint is the sum of every row of a session that started before Through.
// It never holds a key.
type checkpoint struct {
	// The session cannot be resumed without its transcript, so neither is kept without it.
	Transcript string `json:"transcript,omitempty"`

	Base    string    `json:"base"`
	Through time.Time `json:"through"`
	USD     float64   `json:"usd"`
	Rows    int       `json:"rows"`
}

func (c *checkpoint) add(row spendRow) {
	c.USD += row.Spend
	c.Rows++
}

// spendStore keeps one checkpoint file per session. An empty dir keeps nothing.
type spendStore struct {
	dir        string
	transcript string // of the session being looked up, noted in its checkpoint
}

// spendDir puts the checkpoints beside the PID file.
func spendDir(pidFile string) string {
	if pidFile == "" {
		return ""
	}
	return strings.TrimSuffix(pidFile, ".pid") + "-spend"
}

func (s spendStore) file(sessionID string) string {
	if s.dir == "" || sessionID == "" || strings.HasPrefix(sessionID, ".") || strings.ContainsAny(sessionID, `/\`) {
		return ""
	}
	return filepath.Join(s.dir, sessionID+".json")
}

// load returns the checkpoint of a session, only if it was counted on this gateway.
func (s spendStore) load(sessionID, base string) checkpoint {
	fresh := checkpoint{Base: base}
	raw, err := os.ReadFile(s.file(sessionID))
	if err != nil {
		return fresh
	}
	var c checkpoint
	if json.Unmarshal(raw, &c) != nil || c.Base != base {
		return fresh
	}
	return c
}

// save replaces the file in one step. A failure only costs a longer next count.
func (s spendStore) save(sessionID string, c checkpoint) {
	path := s.file(sessionID)
	if path == "" {
		return
	}
	if s.transcript != "" {
		c.Transcript = s.transcript
	}
	raw, err := json.Marshal(c)
	if err != nil || os.MkdirAll(s.dir, 0o700) != nil {
		return
	}
	tmp, err := os.CreateTemp(s.dir, ".tmp-*")
	if err != nil {
		return
	}
	_, werr := tmp.Write(raw)
	if cerr := tmp.Close(); werr != nil || cerr != nil || os.Rename(tmp.Name(), path) != nil {
		os.Remove(tmp.Name())
	}
}

// prune removes the checkpoints whose transcript is gone. A quiet session keeps
// its file, since it can be resumed; the age limit is only for files that do not
// name a transcript.
func (s spendStore) prune(now time.Time) {
	if s.dir == "" {
		return
	}
	entries, err := os.ReadDir(s.dir)
	if err != nil {
		return
	}
	for _, e := range entries {
		info, err := e.Info()
		if err != nil || e.IsDir() {
			continue
		}
		path := filepath.Join(s.dir, e.Name())
		var c checkpoint
		if raw, err := os.ReadFile(path); err == nil && json.Unmarshal(raw, &c) == nil && c.Transcript != "" {
			if _, err := os.Stat(c.Transcript); errors.Is(err, fs.ErrNotExist) {
				os.Remove(path)
			}
		} else if now.Sub(info.ModTime()) > spendStateMaxAge {
			os.Remove(path)
		}
	}
}

// fetchGatewaySpend sums what the gateway recorded for one session that began
// at from.
func fetchGatewaySpend(client *http.Client, store spendStore, base, key, sessionID string, from, now time.Time) (float64, int, error) {
	done := store.load(sessionID, base)
	if done.Through.IsZero() {
		done.Through = from.UTC().Add(-time.Hour).Truncate(time.Second) // allow for clock differences
	}

	for now.Sub(done.Through) > spendStep+spendOverlap {
		end := done.Through.Add(spendStep)
		rows, err := fetchSpendRows(client, base, key, sessionID, done.Through, end)
		if err != nil {
			return 0, 0, err
		}
		for _, row := range rows {
			if row.started.Before(end) { // one that started at the boundary belongs to the next step
				done.add(row)
			}
		}
		done.Through = end
		store.save(sessionID, done)
	}

	recent, err := fetchSpendRows(client, base, key, sessionID, done.Through, now.Add(spendStep))
	if err != nil {
		return 0, 0, err
	}
	// Move the checkpoint up to a safe distance behind the newest row, going by
	// the gateway's clock, not this machine's.
	var newest time.Time
	for _, row := range recent {
		if row.started.After(newest) {
			newest = row.started
		}
	}
	if newest.After(now) {
		newest = now
	}
	through := done.Through
	if t := newest.Add(-spendOverlap).UTC().Truncate(time.Second); !newest.IsZero() && t.After(through) {
		through = t
	}
	var young checkpoint
	for _, row := range recent {
		if row.started.Before(through) {
			done.add(row)
		} else {
			young.add(row)
		}
	}
	done.Through = through
	store.save(sessionID, done)
	return done.USD + young.USD, done.Rows + young.Rows, nil
}

// fetchSpendRows returns the session's rows that started between from and to.
// LiteLLM lets any virtual key read its own rows from /spend/logs/v2, filtered by
// the session id it took from Claude Code's x-claude-code-session-id header.
func fetchSpendRows(client *http.Client, base, key, sessionID string, from, to time.Time) ([]spendRow, error) {
	u, err := url.Parse(base)
	if err != nil {
		return nil, err
	}
	u.Path = strings.TrimRight(u.Path, "/") + "/spend/logs/v2"
	const layout = "2006-01-02 15:04:05"
	q := url.Values{}
	q.Set("session_id", sessionID)
	q.Set("start_date", from.UTC().Format(layout))
	q.Set("end_date", to.UTC().Format(layout))
	q.Set("page_size", strconv.Itoa(gwPageSize))

	var rows []spendRow
	seen := map[string]bool{} // rows arriving while paging push others onto the next page
	for page := 1; ; page++ {
		q.Set("page", strconv.Itoa(page))
		u.RawQuery = q.Encode()
		gwCalls.wait(u.Host)
		listing, err := fetchSpendPage(client, u.String(), key)
		if err != nil {
			return nil, err
		}
		for _, row := range *listing.Data {
			if row.SessionID != sessionID || seen[row.RequestID] { // the gateway's filter matches substrings
				continue
			}
			if row.RequestID != "" {
				seen[row.RequestID] = true
			}
			if row.started, err = time.Parse(time.RFC3339Nano, row.StartTime); err != nil {
				return nil, &gatewayError{Msg: "a row has no usable start time"}
			}
			if !row.started.Before(from) {
				rows = append(rows, row)
			}
		}
		if page >= listing.TotalPages {
			return rows, nil
		}
		if page >= gwMaxPages {
			return nil, errTooManyRows // a partial sum would mislead
		}
	}
}
