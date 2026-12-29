package main

import "time"

// The gateway can lack part of a session: it deletes old spend logs, a key may
// see only its own rows, or the session started on another endpoint. Replies
// well before the oldest row it returned are priced here, so the total does not
// look exact while it is short.

// repliesBefore are the replies this session paid for ahead of the oldest row.
// Copies made by forking or branching a session were billed to the original.
func repliesBefore(records []usageRecord, oldest time.Time) []usageRecord {
	var out []usageRecord
	cutoff := oldest.Add(-activityPad)
	for _, r := range records {
		if !r.copied && r.at.Before(cutoff) {
			out = append(out, r)
		}
	}
	return out
}

func ownReplies(records []usageRecord) []usageRecord {
	out := make([]usageRecord, 0, len(records))
	for _, r := range records {
		if !r.copied {
			out = append(out, r)
		}
	}
	return out
}

// copiedLine reports a transcript line carried over from another session.
func copiedLine(data map[string]interface{}, sessionID string) bool {
	if _, ok := data["forkedFrom"]; ok {
		return true
	}
	from, ok := data["requestSessionId"].(string)
	return ok && from != "" && from != sessionID
}
