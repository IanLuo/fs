package coord_test

import (
	"strings"
	"testing"

	"github.com/flagship-dev/flagship/internal/coord"
	"github.com/flagship-dev/flagship/internal/memory"
)

// aNote writes the line a person writes with memstore's own CLI. It is an event row
// here only because fs has no verb to write a note with — which is the point of the
// note: the preference is data, and the writer is memstore.
func aNote(t *testing.T, s *memory.Store, project, session, text string) {
	t.Helper()
	if err := s.PutEvent(memory.Scope(project), "t-note", session, 1, text, ""); err != nil {
		t.Fatalf("write note: %v", err)
	}
}

// TestDispatchStartsTheKindTheNoteNamesFirst: with no --kind, the project's note
// decides, and the launch row says so.
func TestDispatchStartsTheKindTheNoteNamesFirst(t *testing.T) {
	s, _ := open(t)
	task := add(t, s, "p")
	aNote(t, s, "p", "s-note", "fs.agents: dev = claude, opencode, pi")

	fake := &fakeLauncher{}
	got, err := coord.Dispatch(s, coord.DispatchInput{Project: "p", Task: task.Tid, Dir: t.TempDir()}, fake)
	if err != nil {
		t.Fatalf("dispatch: %v", err)
	}
	if got.Kind != "claude" {
		t.Fatalf("kind = %q, want the note's first kind", got.Kind)
	}
	if len(fake.started) != 1 || fake.started[0].Kind != "claude" {
		t.Fatalf("started %+v, want claude", fake.started)
	}
}

// TestANamedKindBeatsTheNote: a flag is one run's answer, and the note is the
// project's standing one.
func TestANamedKindBeatsTheNote(t *testing.T) {
	s, _ := open(t)
	task := add(t, s, "p")
	aNote(t, s, "p", "s-note", "fs.agents: dev = claude, opencode, pi")

	got, err := coord.Dispatch(s, coord.DispatchInput{Project: "p", Task: task.Tid, Kind: "codex", Dir: t.TempDir()}, &fakeLauncher{})
	if err != nil {
		t.Fatalf("dispatch: %v", err)
	}
	if got.Kind != "codex" {
		t.Fatalf("kind = %q, want the flag's codex", got.Kind)
	}
}

// TestWithNoNoteDispatchStillStartsPi: the note adds a choice, it does not remove the
// default, so a project that writes nothing behaves as it always did.
func TestWithNoNoteDispatchStillStartsPi(t *testing.T) {
	s, _ := open(t)
	task := add(t, s, "p")

	got, err := coord.Dispatch(s, coord.DispatchInput{Project: "p", Task: task.Tid, Dir: t.TempDir()}, &fakeLauncher{})
	if err != nil {
		t.Fatalf("dispatch: %v", err)
	}
	if got.Kind != "pi" {
		t.Fatalf("kind = %q, want the default pi", got.Kind)
	}
}

// TestThePlanPrintsTheKindTheNoteNames: a printed command that depends on a row shows
// that row's answer, so a reader can see which agent the next step starts.
func TestThePlanPrintsTheKindTheNoteNames(t *testing.T) {
	s, _ := open(t)
	task := add(t, s, "p")
	aNote(t, s, "p", "s-note", "fs.agents: dev = claude, opencode, pi")
	if _, err := coord.SetPath(s, coord.PathInput{Project: "p", Path: t.TempDir()}); err != nil {
		t.Fatalf("path: %v", err)
	}

	got := step(t, plan(t, s, coord.StatusInput{}), task.Tid)
	if !strings.HasSuffix(got.Command, "--kind claude") {
		t.Fatalf("command = %q, want it to end --kind claude", got.Command)
	}
}

// TestAPlanWithoutANotePrintsNoKind: a command carries what the project recorded and
// nothing else, so a project that wrote no note reads as unchanged.
func TestAPlanWithoutANotePrintsNoKind(t *testing.T) {
	s, _ := open(t)
	task := add(t, s, "p")
	if _, err := coord.SetPath(s, coord.PathInput{Project: "p", Path: t.TempDir()}); err != nil {
		t.Fatalf("path: %v", err)
	}

	got := step(t, plan(t, s, coord.StatusInput{}), task.Tid)
	if strings.Contains(got.Command, "--kind") {
		t.Fatalf("command = %q, want no kind without a note", got.Command)
	}
}
