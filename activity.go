package main

import (
	"slices"
	"strings"
	"time"
)

// A session spends only while it works, and its transcripts say when that was.
// Long pauses then never have to be asked about.
const (
	activityGap = 2 * time.Hour // quieter than this and two stretches are one
	activityPad = time.Hour     // calls around a stretch, and clock differences
)

type span struct{ from, to time.Time }

// spans is a sorted list of stretches of activity, apart by at least activityGap.
type spans []span

func (s spans) add(t time.Time) spans {
	// the first stretch that ends late enough to reach t
	i, _ := slices.BinarySearchFunc(s, t, func(x span, t time.Time) int {
		if x.to.Add(activityGap).After(t) {
			return 1
		}
		return -1
	})
	if i == len(s) || t.Add(activityGap).Before(s[i].from) || t.Add(activityGap).Equal(s[i].from) {
		return slices.Insert(s, i, span{t, t})
	}
	if t.Before(s[i].from) {
		s[i].from = t
	}
	if t.After(s[i].to) {
		s[i].to = t
	}
	for i+1 < len(s) && s[i+1].from.Before(s[i].to.Add(activityGap)) {
		if s[i+1].to.After(s[i].to) {
			s[i].to = s[i+1].to
		}
		s = slices.Delete(s, i+1, i+2)
	}
	return s
}

// windows are the stretches padded: the only times with spend rows.
func (s spans) windows() spans {
	out := make(spans, len(s))
	for i, x := range s {
		out[i] = span{x.from.Add(-activityPad), x.to.Add(activityPad)}
	}
	return out
}

// lineTime reads a transcript line's timestamp without decoding the line. Lines
// without token counts matter too: they show the session was working.
func lineTime(line string) (time.Time, bool) {
	const field = `"timestamp":"`
	i := strings.LastIndex(line, field)
	if i < 0 {
		return time.Time{}, false
	}
	text, _, found := strings.Cut(line[i+len(field):], `"`)
	if !found {
		return time.Time{}, false
	}
	t, err := time.Parse(time.RFC3339Nano, text)
	return t, err == nil
}
