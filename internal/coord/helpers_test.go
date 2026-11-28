package coord_test

import (
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/flagship-dev/flagship/internal/coord"
	"github.com/flagship-dev/flagship/internal/memory"
)

// open returns a store on a scratch memstore file with a controllable clock. A
// test that needs to watch a lease lapse moves the clock rather than waiting. The
// date is after the three-slot rule's cutoff, so a review a test opens is judged by
// the rule a review is opened under today; beforeSlots moves it back for the rounds
// that were opened earlier.
func open(t *testing.T) (*memory.Store, *time.Time) {
	t.Helper()
	s, err := memory.Open(filepath.Join(t.TempDir(), "memory.db"))
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	s.Clock = func() time.Time { return now }
	return s, &now
}

// beforeSlots moves the fixture clock to a day before the three review questions
// became the close rule, so a review opened from here on closes under the older
// rule: its declared checks and the digest, and nothing about slots.
func beforeSlots(now *time.Time) { *now = time.Date(2026, 10, 31, 12, 0, 0, 0, time.UTC) }

// add records a development task with one declared check.
func add(t *testing.T, s *memory.Store, project string) coord.Task {
	t.Helper()
	task, err := coord.Add(s, coord.AddInput{
		NoSpec:  noSpecFixture,
		Project: project,
		Goal:    "make the thing work",
		Checks:  []string{"go test ./..."},
	})
	if err != nil {
		t.Fatalf("add: %v", err)
	}
	return task
}

// addReview records the review task for a development task.
func addReview(t *testing.T, s *memory.Store, project, dev string) coord.Task {
	t.Helper()
	task, err := coord.Add(s, coord.AddInput{
		Project:  project,
		Goal:     "review " + dev,
		ReviewOf: dev,
	})
	if err != nil {
		t.Fatalf("add review: %v", err)
	}
	return task
}

// seedLaunch records the launch row fs writes when it dispatches session for
// task. A claim needs it — fs dispatch is the only way a worker session starts —
// so a fixture that wants a claim to succeed seeds this instead of starting a
// launcher. The extra is left empty: a claim reads the key, not the details.
func seedLaunch(t *testing.T, s *memory.Store, project, task, session string) {
	t.Helper()
	if err := s.PutLaunch(memory.Scope(project), task, session, "test launch", ""); err != nil && !errors.Is(err, memory.ErrDuplicate) {
		t.Fatalf("seed launch for %s: %v", task, err)
	}
}

// claim takes a task for a session and fails the test if it cannot.
func claim(t *testing.T, s *memory.Store, project, session, task string) coord.Task {
	t.Helper()
	seedLaunch(t, s, project, task, session)
	got, err := coord.Claim(s, coord.ClaimInput{Project: project, Session: session, Task: task})
	if err != nil {
		t.Fatalf("claim %s for %s: %v", task, session, err)
	}
	return got
}

// report records one report and fails the test if it is refused.
func report(t *testing.T, s *memory.Store, in coord.ReportInput) coord.Evidence {
	t.Helper()
	ev, err := coord.Report(s, in)
	if err != nil {
		t.Fatalf("report %s on %s: %v", in.State, in.Task, err)
	}
	return ev
}

// exit is the pointer form the report and evidence types take.
func exit(n int) *int { return &n }

// rows reads one project's listing.
func rows(t *testing.T, s *memory.Store, project string) []memory.Row {
	t.Helper()
	got, err := s.Rows(memory.Scope(project))
	if err != nil {
		t.Fatalf("rows: %v", err)
	}
	return got
}

// countKind counts the rows of one kind in a listing.
func countKind(rs []memory.Row, kind string) int {
	n := 0
	for _, r := range rs {
		if r.Kind == kind {
			n++
		}
	}
	return n
}

// runCheck records a check as a reviewer would: role=review, the exact command and
// the exit code it produced, against the tree the fixture's developer finished.
func runCheck(t *testing.T, s *memory.Store, project, session, task, command string, code int) {
	t.Helper()
	state := "fail"
	if code == 0 {
		state = "pass"
	}
	report(t, s, coord.ReportInput{
		Project: project, Session: session, Task: task, Role: "review",
		State: state, Command: command, Exit: exit(code), Digest: fixtureDigest,
	})
}

// devDone records the development handover the gate now requires: dev-done, with
// the tree it finished.
func devDone(t *testing.T, s *memory.Store, project, session, task string) {
	t.Helper()
	report(t, s, coord.ReportInput{
		Project: project, Session: session, Task: task, State: "dev-done",
		Digest: fixtureDigest, Note: "ready for review",
	})
}

// slotPass records the three review questions as passed at a tree: the answers a
// close under the current rule needs, from the reviewer that ran them.
// slotPass answers the three review questions. The fixtures record no governing
// document, so the spec question is answered by the recorded gap: a verdict there
// is refused, because a task cannot be judged against a standard it said it had
// none of.
func slotPass(t *testing.T, s *memory.Store, project, session, task, digest string) {
	t.Helper()
	report(t, s, coord.ReportInput{
		Project: project, Session: session, Task: task, Role: "review",
		Slot: "spec", None: noSpecFixture, Digest: digest,
	})
	for _, slot := range []string{"tests", "regression"} {
		report(t, s, coord.ReportInput{
			Project: project, Session: session, Task: task, Role: "review",
			State: "pass", Slot: slot, Command: "check " + slot, Exit: exit(0), Digest: digest,
		})
	}
}

// fixtureDigest is the tree the test rounds develop and review. One value, so a
// pass and a dev-done agree unless a test deliberately makes them differ.
const fixtureDigest = "abc1234"

// noSpecFixture is the reason the tests that are not about the standard record for
// a task no locked document governs: AC1 refuses a task that names neither.
const noSpecFixture = "fixture: no locked document governs this change"
