package coord

import (
	"testing"
	"time"

	"github.com/flagship-dev/flagship/internal/memory"
)

// aRow is a row as the reader sees it: a note is text, and where the text came from
// (memstore's CLI, a report) is not the reader's business.
func aRow(text string, at time.Time, id string) memory.Row {
	return memory.Row{Kind: "knowledge", Text: text, Ts: at, OriginID: id}
}

func TestALadderIsReadPerRole(t *testing.T) {
	n := "fs.agents: dev = claude, opencode, pi | review = opencode, pi"
	if got := parseAgents(n, "dev"); len(got) != 3 || got[0] != "claude" || got[2] != "pi" {
		t.Fatalf("dev = %v", got)
	}
	if got := parseAgents(n, "review"); len(got) != 2 || got[0] != "opencode" {
		t.Fatalf("review = %v", got)
	}
	if got := parseAgents(n, "other"); got != nil {
		t.Fatalf("other = %v, want nothing", got)
	}
}

func TestALadderThatSaysNothingAnswersNothing(t *testing.T) {
	for _, n := range []string{"", "fs.agents:", "fs.agents: dev = , ", "fs.agents: dev", "not a note"} {
		if got := parseAgents(n, "dev"); len(got) != 0 {
			t.Fatalf("%q = %v, want nothing", n, got)
		}
	}
}

func TestTheNewestNoteWins(t *testing.T) {
	now := time.Now()
	rows := []memory.Row{
		aRow("fs.agents: dev = claude", now, "a"),
		aRow("fs.agents: dev = codex", now, "b"),
	}
	if got := agentLadder(rows, "dev"); len(got) != 1 || got[0] != "codex" {
		t.Fatalf("same second: %v, want the row written later", got)
	}
	rows[1].Ts = now.Add(-time.Minute)
	if got := agentLadder(rows, "dev"); len(got) != 1 || got[0] != "claude" {
		t.Fatalf("later row wins: %v, want claude", got)
	}
}

// TestANoteIsOneLine: a report that quotes the note is not a preference, and a note
// buried in prose is not one either.
func TestANoteIsOneLine(t *testing.T) {
	now := time.Now()
	rows := []memory.Row{aRow("I set\n  fs.agents: dev = claude\nand left it", now, "a")}
	if got := agentLadder(rows, "dev"); len(got) != 1 || got[0] != "claude" {
		t.Fatalf("got %v, want the line the note is on", got)
	}
	// The rest of the line is kept as written, not repaired: a kind with a space in
	// it fails the id check at dispatch and is refused by name, which is louder than
	// guessing which word was the agent.
	rows = []memory.Row{aRow("fs.agents: dev = claude then codex", now, "a")}
	if got := parseAgents(noteLine(rows[0].Text), "dev"); len(got) != 1 || got[0] != "claude then codex" {
		t.Fatalf("got %v, want the line after the equals sign, kept as written", got)
	}
}
