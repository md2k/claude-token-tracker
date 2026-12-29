package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// Claude Code writes each subagent's messages to its own file, beside a status
// file: <session>/subagents/agent-<id>.jsonl and agent-<id>.meta.json. The main
// transcript holds none of that usage.

// subagentStale bounds how long a silent subagent without a "finished" mark
// still counts as running, so one that was killed does not stay forever.
const subagentStale = 15 * time.Minute

type subagentFile struct {
	offset int64
	size   int64
	mod    time.Time
}

// readCompleteLines calls fn for every newline-terminated line after offset and
// returns the offset behind the last one. An unfinished last line is left for
// the next read; reading it early would lose it.
func readCompleteLines(path string, offset int64, maxLine int, fn func(string)) (int64, error) {
	file, err := os.Open(path)
	if err != nil {
		return offset, err
	}
	defer file.Close()

	info, err := file.Stat()
	if err != nil {
		return offset, err
	}
	if offset > info.Size() {
		offset = 0 // the file was rewritten
	}
	if _, err := file.Seek(offset, 0); err != nil {
		return offset, err
	}

	scanner := bufio.NewScanner(file)
	scanner.Buffer(make([]byte, 64*1024), maxLine)
	scanner.Split(func(data []byte, atEOF bool) (int, []byte, error) {
		if i := bytes.IndexByte(data, '\n'); i >= 0 {
			offset += int64(i + 1)
			return i + 1, data[:i], nil
		}
		return 0, nil, nil
	})
	for scanner.Scan() {
		fn(scanner.Text())
	}
	return offset, scanner.Err()
}

func subagentDir(transcript string) string {
	return filepath.Join(strings.TrimSuffix(transcript, ".jsonl"), "subagents")
}

// scanSubagents adds what is new in the subagent transcripts to the session
// totals, and returns how many subagents are running and how many there were.
func (t *SessionTracker) scanSubagents(now time.Time) (running, total int) {
	t.subMu.Lock()
	defer t.subMu.Unlock()

	type agent struct {
		meta string
		last time.Time
	}
	agents := map[string]*agent{}

	// A session without subagents has no directory; the walk then does nothing.
	filepath.WalkDir(subagentDir(t.path), func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasPrefix(d.Name(), "agent-") {
			return nil
		}
		base, isMeta := strings.CutSuffix(path, ".meta.json")
		if !isMeta {
			var isLog bool
			if base, isLog = strings.CutSuffix(path, ".jsonl"); !isLog {
				return nil
			}
		}
		info, err := d.Info()
		if err != nil {
			return nil
		}
		a := agents[base]
		if a == nil {
			a = &agent{}
			agents[base] = a
		}
		if info.ModTime().After(a.last) {
			a.last = info.ModTime()
		}
		if isMeta {
			a.meta = path
			return nil
		}
		t.readSubagent(path, info)
		return nil
	})

	for _, a := range agents {
		if a.meta != "" && now.Sub(a.last) < subagentStale && !subagentFinished(a.meta) {
			running++
		}
	}
	return running, len(agents)
}

// subagentsLastMod is when a subagent transcript last changed, zero with none.
func (t *SessionTracker) subagentsLastMod() time.Time {
	t.subMu.Lock()
	defer t.subMu.Unlock()
	var last time.Time
	for _, f := range t.subFiles {
		if f.mod.After(last) {
			last = f.mod
		}
	}
	return last
}

// readSubagent must be called with t.subMu held.
func (t *SessionTracker) readSubagent(path string, info fs.FileInfo) {
	f := t.subFiles[path]
	if f.size == info.Size() && f.mod.Equal(info.ModTime()) {
		return
	}
	offset, err := readCompleteLines(path, f.offset, daemon.config.MaxScanBufferSize, func(line string) {
		t.applyLine(line, true)
	})
	if err != nil {
		if logger != nil {
			logger.Printf("Error parsing %s: %v", path, err)
		}
		return
	}
	t.subFiles[path] = subagentFile{offset: offset, size: info.Size(), mod: info.ModTime()}
}

func subagentFinished(meta string) bool {
	raw, err := os.ReadFile(meta)
	if err != nil {
		return false
	}
	var status struct {
		Finished bool `json:"finished"`
	}
	return json.Unmarshal(raw, &status) == nil && status.Finished
}
