package coord

import (
	"strings"

	"github.com/flagship-dev/flagship/internal/memory"
)

// agentNote is the line a project writes to say which agent kinds its work is
// tried with. It is one row in the project's scope, written with memstore's own
// CLI, because a preference is data about a project and not an operation on the
// protocol: an fs verb for it would be surface the contract never asked for.
//
//	memstore put -scope fs:fs -kind knowledge -title agents \
//	  -text 'fs.agents: dev = claude, opencode, pi | review = claude'
const agentNote = "fs.agents:"

// agentLadder is the kinds a role is tried with, in order, from the newest note in
// the project's rows. The first kind is the one dispatch uses; the rest are there
// for a reader, and for the next round when a kind stops working.
//
// A note that names no kinds answers nothing, and no note answers nothing: the
// built-in default then stands, which is what happened before anyone wrote one. A
// typo must not start an agent nobody asked for, so the reading is strict and the
// fallback is the old behaviour.
func agentLadder(rows []memory.Row, role string) []string {
	var newest, at, id string
	for _, r := range rows {
		line := noteLine(r.Text)
		if line == "" {
			continue
		}
		// Two notes written in one second have no order the clock can give, so the
		// origin id decides: rows are append-only, so the later id was written later.
		stamp := r.Ts.Format("20060102T150405.000000000")
		if at == "" || stamp > at || (stamp == at && r.OriginID > id) {
			newest, at, id = line, stamp, r.OriginID
		}
	}
	return parseAgents(newest, role)
}

// noteLine is the agent note a row carries, or "" when it carries none. A note is a
// line of its own: a report that happens to quote one is not a preference.
func noteLine(text string) string {
	for _, line := range strings.Split(text, "\n") {
		if trimmed := strings.TrimSpace(line); strings.HasPrefix(trimmed, agentNote) {
			return trimmed
		}
	}
	return ""
}

// parseAgents reads one role's list out of a note. An unknown role and an empty list
// both answer nothing: a note is read for what it says, not repaired into what it
// might have meant.
func parseAgents(note, role string) []string {
	if note == "" {
		return nil
	}
	for _, part := range strings.Split(strings.TrimPrefix(note, agentNote), "|") {
		name, list, ok := strings.Cut(part, "=")
		if !ok || strings.TrimSpace(name) != role {
			continue
		}
		var out []string
		for _, kind := range strings.Split(list, ",") {
			if kind = strings.TrimSpace(kind); kind != "" {
				out = append(out, kind)
			}
		}
		return out
	}
	return nil
}
