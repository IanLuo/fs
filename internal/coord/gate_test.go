package coord_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/flagship-dev/flagship/internal/coord"
	"github.com/flagship-dev/flagship/internal/memory"
)

// reviewFixture is a development task, its review task, and both held: the state
// every gate case starts from.
func reviewFixture(t *testing.T) (*memory.Store, coord.Task, coord.Task) {
	s, _ := open(t)
	dev := add(t, s, "p")
	review := addReview(t, s, "p", dev.Tid)
	claim(t, s, "p", "s-dev", dev.Tid)
	devDone(t, s, "p", "s-dev", dev.Tid)
	claim(t, s, "p", "s-rev", review.Tid)
	return s, dev, review
}

// TestDevDoneNeedsAReviewTask is P0-1's acceptance test: a development task
// reports dev-done only once its review task exists. The refusal names the task
// that is missing and the verb that creates it, and the same report is accepted
// after that task is added.
func TestDevDoneNeedsAReviewTask(t *testing.T) {
	s, _ := open(t)
	dev := add(t, s, "p")
	claim(t, s, "p", "s-dev", dev.Tid)

	_, err := coord.Report(s, coord.ReportInput{Project: "p", Session: "s-dev", Task: dev.Tid, State: "dev-done"})
	if err == nil {
		t.Fatal("dev-done was recorded with no review task")
	}
	for _, want := range []string{"no review task", dev.Tid, "--review-of"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("refusal %q does not name %q", err, want)
		}
	}
	// The refused report left nothing behind: the round has not moved.
	st, err := coord.Status(s, coord.StatusInput{Project: "p"})
	if err != nil {
		t.Fatal(err)
	}
	if got := st.Projects[0].Tasks[0]; got.RoundState != "" || len(got.Evidence) != 0 {
		t.Fatalf("task = %+v, want no round state and no evidence after a refusal", got)
	}

	// With the review task in place the same report is accepted.
	addReview(t, s, "p", dev.Tid)
	report(t, s, coord.ReportInput{Project: "p", Session: "s-dev", Task: dev.Tid, State: "dev-done", Digest: "abc1234"})
	st, err = coord.Status(s, coord.StatusInput{Project: "p"})
	if err != nil {
		t.Fatal(err)
	}
	for _, task := range st.Projects[0].Tasks {
		if task.Task == dev.Tid && task.RoundState != coord.RoundReviewOpen {
			t.Fatalf("round_state = %q, want %q once the review task exists", task.RoundState, coord.RoundReviewOpen)
		}
	}
}

// TestRoundStateMarksAStalledRound: a dev-done written before the refusal above
// existed still stalls a round, and append-only records cannot rewrite it. Status
// derives the stall so a reader sees it without knowing to look.
func TestRoundStateMarksAStalledRound(t *testing.T) {
	s, _ := open(t)
	dev := add(t, s, "p")
	claim(t, s, "p", "s-dev", dev.Tid)

	// The row an older fs wrote: dev-done with no review task in existence.
	extra := `{"state":"dev-done","role":"dev","digest":"abc123"}`
	if err := s.PutEvent(memory.Scope("p"), dev.Tid, "s-dev", 1, "dev-done", extra); err != nil {
		t.Fatalf("forge the older dev-done: %v", err)
	}

	round := func() map[string]string {
		t.Helper()
		st, err := coord.Status(s, coord.StatusInput{Project: "p"})
		if err != nil {
			t.Fatal(err)
		}
		out := map[string]string{}
		for _, task := range st.Projects[0].Tasks {
			out[task.Task] = task.RoundState
		}
		return out
	}

	if got := round()[dev.Tid]; got != coord.RoundAwaitingReview {
		t.Fatalf("round_state = %q, want %q for a dev-done with no review task", got, coord.RoundAwaitingReview)
	}

	review := addReview(t, s, "p", dev.Tid)
	got := round()
	if got[dev.Tid] != coord.RoundReviewOpen || got[review.Tid] != coord.RoundReviewOpen {
		t.Fatalf("round_state = %v, want review-open on both the development task and its review", got)
	}

	// A verdict ends the wait; the round is no longer between two steps.
	claim(t, s, "p", "s-rev", review.Tid)
	report(t, s, coord.ReportInput{Project: "p", Session: "s-rev", Task: review.Tid, Role: "review", State: "fail", Note: "parser misses empty input"})
	if got := round(); got[review.Tid] != "" || got[dev.Tid] != "" {
		t.Fatalf("round_state = %v, want nothing on either task once a verdict is recorded: a"+
			" negative verdict ends the round instead of leaving work between two steps", got)
	}
}

// TestRoundStateWaitsAgainAfterAFailedRound: a fail ends the round but not the
// work. The same two tasks go round again, so once the developer reports a new
// commit the wait is a review again — the older verdict is history, not an answer
// to a report it predates.
func TestRoundStateWaitsAgainAfterAFailedRound(t *testing.T) {
	s, now := open(t)
	dev := add(t, s, "p")
	review := addReview(t, s, "p", dev.Tid)
	claim(t, s, "p", "s-dev", dev.Tid)
	report(t, s, coord.ReportInput{Project: "p", Session: "s-dev", Task: dev.Tid, State: "dev-done", Digest: "aaa1111", Note: "ready"})
	claim(t, s, "p", "s-rev", review.Tid)
	report(t, s, coord.ReportInput{Project: "p", Session: "s-rev", Task: review.Tid, Role: "review", State: "fail", Note: "the parser misses empty input"})

	round := func() map[string]string {
		t.Helper()
		st, err := coord.Status(s, coord.StatusInput{Project: "p"})
		if err != nil {
			t.Fatal(err)
		}
		out := map[string]string{}
		for _, task := range st.Projects[0].Tasks {
			out[task.Task] = task.RoundState
		}
		return out
	}
	if got := round(); got[dev.Tid] != "" || got[review.Tid] != "" {
		t.Fatalf("round_state = %v after the fail, want empty on both", got)
	}

	// A day later: the leases have lapsed, the developer has fixed the parser and
	// reports the new commit on the same task.
	s.Clock = func() time.Time { return now.Add(24 * time.Hour) }
	claim(t, s, "p", "s-dev", dev.Tid)
	report(t, s, coord.ReportInput{Project: "p", Session: "s-dev", Task: dev.Tid, State: "dev-done", Digest: "bbb2222", Note: "empty input handled"})

	if got := round(); got[dev.Tid] != coord.RoundReviewOpen || got[review.Tid] != coord.RoundReviewOpen {
		t.Fatalf("round_state = %v, want %q on both: the older verdict answered the older commit",
			got, coord.RoundReviewOpen)
	}
}

// TestDevDoneNeedsADigest is P1-1's first half: a dev-done names the tree it
// finished, because the review is a judgement about one commit. Without it a later
// question — which commit did this pass bless? — has no answer in the records.
func TestDevDoneNeedsADigest(t *testing.T) {
	s, _ := open(t)
	dev := add(t, s, "p")
	addReview(t, s, "p", dev.Tid)
	claim(t, s, "p", "s-dev", dev.Tid)

	_, err := coord.Report(s, coord.ReportInput{Project: "p", Session: "s-dev", Task: dev.Tid, State: "dev-done"})
	if err == nil {
		t.Fatal("a dev-done with no digest was recorded")
	}
	if !strings.Contains(err.Error(), "--digest") {
		t.Fatalf("refusal %q does not name --digest", err)
	}
	// A fail or a progress report needs none: a fail may be against a draft.
	report(t, s, coord.ReportInput{Project: "p", Session: "s-dev", Task: dev.Tid, State: "progress", Note: "reworking"})
}

// TestDoneComparesTheReviewersTree is P1-1's second half: the reviewer's passing
// run names the tree it ran against, and the gate refuses to close a round when
// that is not the tree the developer finished.
func TestDoneComparesTheReviewersTree(t *testing.T) {
	s, _ := open(t)
	dev := add(t, s, "p")
	review := addReview(t, s, "p", dev.Tid)
	claim(t, s, "p", "s-dev", dev.Tid)
	devDone(t, s, "p", "s-dev", dev.Tid)
	claim(t, s, "p", "s-rev", review.Tid)

	// The reviewer ran the declared check against another tree: the checks pass,
	// and the verdict would name a tree the developer never finished.
	report(t, s, coord.ReportInput{
		Project: "p", Session: "s-rev", Task: review.Tid, Role: "review",
		State: "pass", Command: dev.Checks[0], Exit: exit(0), Digest: "def5678",
	})
	_, err := coord.Done(s, coord.DoneInput{Project: "p", Session: "s-rev", Task: review.Tid})
	if err == nil {
		t.Fatal("completion passed on a reviewer run against a different tree")
	}
	for _, want := range []string{"def5678", fixtureDigest} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("refusal %q does not name %q", err, want)
		}
	}
	assertOpen(t, s, dev.Tid)
	assertOpen(t, s, review.Tid)

	// A pass that names no tree cannot be compared, so it cannot close either.
	report(t, s, coord.ReportInput{
		Project: "p", Session: "s-rev", Task: review.Tid, Role: "review",
		State: "pass", Command: dev.Checks[0], Exit: exit(0),
	})
	_, err = coord.Done(s, coord.DoneInput{Project: "p", Session: "s-rev", Task: review.Tid})
	if err == nil {
		t.Fatal("completion passed on a reviewer run that named no tree")
	}
	if !strings.Contains(err.Error(), "no digest") || !strings.Contains(err.Error(), fixtureDigest) {
		t.Fatalf("refusal %q does not name the missing digest and the tree it must match", err)
	}

	// Re-run against the tree the developer finished: equal digests close the round.
	report(t, s, coord.ReportInput{
		Project: "p", Session: "s-rev", Task: review.Tid, Role: "review",
		State: "pass", Command: dev.Checks[0], Exit: exit(0), Digest: fixtureDigest,
	})
	slotPass(t, s, "p", "s-rev", review.Tid, fixtureDigest)
	if _, err := coord.Done(s, coord.DoneInput{Project: "p", Session: "s-rev", Task: review.Tid}); err != nil {
		t.Fatalf("equal digests did not close the round: %v", err)
	}

	// The closed round still says which tree it blessed: the developer's handover and
	// the reviewer's run both carry it, in status.
	st, err := coord.Status(s, coord.StatusInput{Project: "p"})
	if err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	for _, task := range st.Projects[0].Tasks {
		for _, ev := range task.Evidence {
			if ev.Digest == fixtureDigest {
				seen[task.Task+" "+ev.State] = true
			}
		}
	}
	if !seen[dev.Tid+" dev-done"] || !seen[review.Tid+" pass"] {
		t.Fatalf("status digests = %v, want the dev-done and the pass naming %s", seen, fixtureDigest)
	}
}

// TestDoneRefusesTheDevelopersCheckout is P1-2's acceptance test: the gate records
// the directory the reviewer signed from, refuses a signature made in the
// developer's own checkout, and compares resolved directories rather than
// spellings.
func TestDoneRefusesTheDevelopersCheckout(t *testing.T) {
	s, _ := open(t)
	checkout := t.TempDir()   // where the developer worked
	reviewTree := t.TempDir() // the reviewer's own directory
	dev, err := coord.Add(s, coord.AddInput{
		NoSpec:  noSpecFixture,
		Project: "p", Goal: "work", Checks: []string{"go test ./..."}, Path: checkout,
	})
	if err != nil {
		t.Fatalf("add: %v", err)
	}
	review := addReview(t, s, "p", dev.Tid)
	claim(t, s, "p", "s-dev", dev.Tid)
	devDone(t, s, "p", "s-dev", dev.Tid)
	claim(t, s, "p", "s-rev", review.Tid)
	runCheck(t, s, "p", "s-rev", review.Tid, dev.Checks[0], 0)

	// Signing from the developer's checkout is one context twice: refused, with both
	// directories named, and nothing closed. Every check passed, so the refusal is
	// about where the signature was made and nothing else.
	_, err = coord.Done(s, coord.DoneInput{Project: "p", Session: "s-rev", Task: review.Tid, Dir: checkout})
	if err == nil {
		t.Fatal("completion passed from the developer's checkout")
	}
	for _, want := range []string{checkout, dev.ProjectPath, dev.Tid, "not independent"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("refusal %q does not name %q", err, want)
		}
	}
	assertOpen(t, s, dev.Tid)
	assertOpen(t, s, review.Tid)

	// An alias of that directory is that directory: the comparison is resolved, so a
	// second spelling cannot sign what the first one may not.
	alias := filepath.Join(t.TempDir(), "checkout-alias")
	if err := os.Symlink(checkout, alias); err != nil {
		t.Fatalf("symlink: %v", err)
	}
	_, err = coord.Done(s, coord.DoneInput{Project: "p", Session: "s-rev", Task: review.Tid, Dir: alias})
	if err == nil {
		t.Fatal("a symlinked spelling of the developer's checkout was accepted")
	}
	if !strings.Contains(err.Error(), alias) || !strings.Contains(err.Error(), checkout) {
		t.Fatalf("refusal %q does not name both spellings %q and %q", err, alias, checkout)
	}

	// A signature from the reviewer's own tree closes the round, and the record says
	// where it was made; `fs status` reads it off the closed round.
	slotPass(t, s, "p", "s-rev", review.Tid, fixtureDigest)
	if _, err := coord.Done(s, coord.DoneInput{Project: "p", Session: "s-rev", Task: review.Tid, Dir: reviewTree}); err != nil {
		t.Fatalf("a signature from the review worktree did not close the round: %v", err)
	}
	ev := newestEvidence(t, s, "p", review.Tid)
	if ev.State != "closed" || ev.Role != "review" || ev.Session != "s-rev" {
		t.Fatalf("newest evidence = %+v, want the review's close", ev)
	}
	if !strings.Contains(ev.Note, reviewTree) {
		t.Fatalf("close note = %q, want the signing directory %q", ev.Note, reviewTree)
	}
	if ev.Digest != fixtureDigest {
		t.Fatalf("close digest = %q, want the tree it blessed %q", ev.Digest, fixtureDigest)
	}

	// A development row with no recorded path is a round from before paths were
	// recorded. There is no fact to compare, so a signature is not refused on one
	// that was never written down.
	old := add(t, s, "p")
	oldReview := addReview(t, s, "p", old.Tid)
	claim(t, s, "p", "s-dev2", old.Tid)
	devDone(t, s, "p", "s-dev2", old.Tid)
	claim(t, s, "p", "s-rev2", oldReview.Tid)
	runCheck(t, s, "p", "s-rev2", oldReview.Tid, old.Checks[0], 0)
	slotPass(t, s, "p", "s-rev2", oldReview.Tid, fixtureDigest)
	if _, err := coord.Done(s, coord.DoneInput{Project: "p", Session: "s-rev2", Task: oldReview.Tid, Dir: reviewTree}); err != nil {
		t.Fatalf("a round with no recorded developer path refused a signature: %v", err)
	}
}

// TestCloseIsRecordedForEveryClosedTask is P2's acceptance test: a close used to
// leave no row, so a round's duration and a review's latency could not be measured
// from the records. Each closed task now carries one close, after its own steps, so
// claim to close and dev-done to close are computable from rows alone.
func TestCloseIsRecordedForEveryClosedTask(t *testing.T) {
	s, now := open(t)
	dev := add(t, s, "p")
	review := addReview(t, s, "p", dev.Tid)
	claim(t, s, "p", "s-dev", dev.Tid)
	*now = now.Add(30 * time.Second)
	devDone(t, s, "p", "s-dev", dev.Tid)
	handover := *now
	*now = now.Add(30 * time.Second)
	claim(t, s, "p", "s-rev", review.Tid)
	reviewClaimed := *now
	*now = now.Add(60 * time.Second)
	runCheck(t, s, "p", "s-rev", review.Tid, dev.Checks[0], 0)

	// A caller cannot report a close: it is the gate's word, not a report state.
	_, err := coord.Report(s, coord.ReportInput{Project: "p", Session: "s-rev", Task: review.Tid, State: "closed"})
	if err == nil {
		t.Fatal("a caller reported state closed")
	}

	*now = now.Add(60 * time.Second)
	signedAt := *now
	signedFrom := t.TempDir()
	slotPass(t, s, "p", "s-rev", review.Tid, fixtureDigest)
	if _, err := coord.Done(s, coord.DoneInput{Project: "p", Session: "s-rev", Task: review.Tid, Dir: signedFrom}); err != nil {
		t.Fatalf("done: %v", err)
	}

	for _, tid := range []string{review.Tid, dev.Tid} {
		var closes []map[string]any
		for _, ev := range eventRows(t, s, "p", tid) {
			if ev["state"] == "closed" {
				closes = append(closes, ev)
			}
		}
		if len(closes) != 1 {
			t.Fatalf("task %s carries %d close rows, want exactly one: %v", tid, len(closes), closes)
		}
		closed := closes[0]
		if closed["role"] != "review" || closed["session"] != "s-rev" || closed["digest"] != fixtureDigest {
			t.Fatalf("close on %s = %v, want the reviewer's session and the blessed tree", tid, closed)
		}
		at, ok := closed["at"].(time.Time)
		if !ok || !at.Equal(signedAt) {
			t.Fatalf("close on %s at %v, want %s", tid, closed["at"], signedAt)
		}
		// The two numbers the round is defended with, from rows alone.
		if !at.After(handover) {
			t.Fatalf("close on %s at %s is not after its dev-done at %s", tid, at, handover)
		}
		if !at.After(reviewClaimed) {
			t.Fatalf("close on %s at %s is not after the review claim at %s", tid, at, reviewClaimed)
		}
		note, _ := closed["note"].(string)
		if !strings.Contains(note, signedFrom) {
			t.Fatalf("close note on %s = %q, want where the signature was made", tid, note)
		}
	}

	// Status stays additive: the close is in the evidence, and the cells a reader acts
	// on keep their own vocabulary — a close is not an agent state.
	st, err := coord.Status(s, coord.StatusInput{Project: "p"})
	if err != nil {
		t.Fatal(err)
	}
	tasks := map[string]coord.TaskStatus{}
	for _, task := range st.Projects[0].Tasks {
		tasks[task.Task] = task
	}
	if got := tasks[review.Tid].Agent.State; got != "pass" {
		t.Fatalf("review agent state = %q, want the verdict the close rests on", got)
	}
	if got := tasks[dev.Tid].Agent.Reported; got != "dev-done" {
		t.Fatalf("development agent reads %q, want the dev-done the close followed", got)
	}
	var verdict bool
	for _, ev := range tasks[review.Tid].Evidence {
		if ev.State == "pass" && ev.Command == dev.Checks[0] {
			verdict = true
		}
	}
	if !verdict {
		t.Fatalf("evidence = %+v, want the passing run still there", tasks[review.Tid].Evidence)
	}
}

// eventRows is one task's report rows with their extras decoded, oldest first: what
// a reader measuring a round works from, without going through status.
func eventRows(t *testing.T, s *memory.Store, project, tid string) []map[string]any {
	t.Helper()
	var out []map[string]any
	for _, r := range rows(t, s, project) {
		if r.Kind != memory.KindEvent || r.Task() != tid {
			continue
		}
		var ex map[string]any
		if err := json.Unmarshal([]byte(r.Extra), &ex); err != nil {
			t.Fatalf("task %s: unreadable event %d: %v", tid, r.ID, err)
		}
		ex["at"], ex["session"] = r.Ts, r.Session()
		out = append(out, ex)
	}
	return out
}

// newestEvidence is one task's newest report, as status shows it.
func newestEvidence(t *testing.T, s *memory.Store, project, tid string) coord.Evidence {
	t.Helper()
	st, err := coord.Status(s, coord.StatusInput{Project: project})
	if err != nil {
		t.Fatalf("status: %v", err)
	}
	for _, task := range st.Projects[0].Tasks {
		if task.Task != tid {
			continue
		}
		if len(task.Evidence) == 0 {
			t.Fatalf("task %s carries no evidence", tid)
		}
		return task.Evidence[0]
	}
	t.Fatalf("no task %s in status", tid)
	return coord.Evidence{}
}

// TestDoneRefusesWithoutReviewerRunChecks is the "missing required check" case: the
// developer's own report is not evidence of an independent check.
func TestDoneRefusesWithoutReviewerRunChecks(t *testing.T) {
	s, dev, review := reviewFixture(t)
	// The developer runs the check and reports it. It is not evidence: the run has
	// to come from the reviewer, on the review task.
	report(t, s, coord.ReportInput{
		Project: "p", Session: "s-dev", Task: dev.Tid, State: "pass",
		Command: dev.Checks[0], Exit: exit(0),
	})

	_, err := coord.Done(s, coord.DoneInput{Project: "p", Session: "s-rev", Task: review.Tid})
	if err == nil {
		t.Fatal("completion passed with no reviewer-run check")
	}
	if !strings.Contains(err.Error(), dev.Checks[0]) {
		t.Fatalf("refusal %q does not name the missing check %q", err, dev.Checks[0])
	}
	assertOpen(t, s, dev.Tid)
	assertOpen(t, s, review.Tid)
}

// TestDoneRefusesAFailingCheck: a non-zero result leaves the task incomplete and the
// record keeps the exact command and exit code that refused it.
func TestDoneRefusesAFailingCheck(t *testing.T) {
	s, dev, review := reviewFixture(t)
	runCheck(t, s, "p", "s-rev", review.Tid, dev.Checks[0], 1)

	_, err := coord.Done(s, coord.DoneInput{Project: "p", Session: "s-rev", Task: review.Tid})
	if err == nil {
		t.Fatal("completion passed with a failing check")
	}
	if !strings.Contains(err.Error(), "exit 1") {
		t.Fatalf("refusal %q does not record the exit code", err)
	}
	assertOpen(t, s, dev.Tid)

	// The refusal is recorded: the next reader does not have to re-derive why.
	st, err := coord.Status(s, coord.StatusInput{Project: "p"})
	if err != nil {
		t.Fatal(err)
	}
	var found bool
	for _, task := range st.Projects[0].Tasks {
		if task.Task != review.Tid {
			continue
		}
		for _, ev := range task.Evidence {
			if ev.State == "refused" && ev.Role == "review" && ev.Command == "" && strings.Contains(ev.Note, "completion refused") {
				found = true
			}
		}
	}
	if !found {
		t.Fatal("the refusal was not recorded on the review task")
	}
}

// TestCompletionRefusalIsNotAVerdict: the gate declining to close is not a
// reviewer's judgement that a check failed. It is recorded as `refused`, the task
// stays open, and a later recorded run still closes it as pass.
func TestCompletionRefusalIsNotAVerdict(t *testing.T) {
	s, dev, review := reviewFixture(t)

	// No reviewer run of the declared check: the gate declines to close.
	if _, err := coord.Done(s, coord.DoneInput{Project: "p", Session: "s-rev", Task: review.Tid}); err == nil {
		t.Fatal("completion passed with no reviewer-run check")
	}
	assertOpen(t, s, dev.Tid)
	assertOpen(t, s, review.Tid)

	// A reader must see a refusal, not a verdict: the newest word on the review is
	// `refused`, with the reviewer role and the reason.
	st, err := coord.Status(s, coord.StatusInput{Project: "p"})
	if err != nil {
		t.Fatal(err)
	}
	var got coord.TaskStatus
	for _, task := range st.Projects[0].Tasks {
		if task.Task == review.Tid {
			got = task
		}
	}
	if got.Agent.State != "refused" || got.Agent.Role != "review" {
		t.Fatalf("agent = %+v, want the reviewer's refusal, not a verdict", got.Agent)
	}
	if len(got.Evidence) == 0 || got.Evidence[0].State != "refused" {
		t.Fatalf("evidence = %+v, want the refusal as the newest word", got.Evidence)
	}

	// The same reviewer runs the check and completes: the round closes as pass.
	runCheck(t, s, "p", "s-rev", review.Tid, dev.Checks[0], 0)
	slotPass(t, s, "p", "s-rev", review.Tid, fixtureDigest)
	result, err := coord.Done(s, coord.DoneInput{Project: "p", Session: "s-rev", Task: review.Tid})
	if err != nil {
		t.Fatalf("a recorded run did not let completion through: %v", err)
	}
	if result.Dev != dev.Tid || result.Review != review.Tid {
		t.Fatalf("result = %+v, want both tasks closed", result)
	}
	for _, r := range rows(t, s, "p") {
		if r.Kind == memory.KindTask && (r.Task() == dev.Tid || r.Task() == review.Tid) && !r.Closed {
			t.Fatalf("task %s is not closed after the recorded run", r.Task())
		}
	}
}

// TestReviewFailIsStillAVerdict is the mirror of the refusal case: a genuine
// reviewer failure keeps its own state, reads as a verdict, and leaves the
// development task open.
func TestReviewFailIsStillAVerdict(t *testing.T) {
	s, dev, review := reviewFixture(t)
	report(t, s, coord.ReportInput{
		Project: "p", Session: "s-rev", Task: review.Tid, Role: "review",
		State: "fail", Note: "the parser misses empty input",
	})
	assertOpen(t, s, dev.Tid)
	assertOpen(t, s, review.Tid)

	st, err := coord.Status(s, coord.StatusInput{Project: "p"})
	if err != nil {
		t.Fatal(err)
	}
	var got coord.TaskStatus
	for _, task := range st.Projects[0].Tasks {
		if task.Task == review.Tid {
			got = task
		}
	}
	if got.Agent.State != "fail" || got.Agent.Role != "review" {
		t.Fatalf("agent = %+v, want the reviewer's fail still read as a verdict", got.Agent)
	}

	// A real fail still refuses completion and leaves the development task open.
	if _, err := coord.Done(s, coord.DoneInput{Project: "p", Session: "s-rev", Task: review.Tid}); err == nil {
		t.Fatal("completion passed on a failed review")
	}
	assertOpen(t, s, dev.Tid)
	assertOpen(t, s, review.Tid)
}

// TestDoneRefusesAPartialCheckSet: every declared check is required, not one of
// them. A task that declared two cannot be completed on the strength of one.
func TestDoneRefusesAPartialCheckSet(t *testing.T) {
	s, _ := open(t)
	dev, err := coord.Add(s, coord.AddInput{
		NoSpec:  noSpecFixture,
		Project: "p", Goal: "two checks", Checks: []string{"go test ./...", "go vet ./..."},
	})
	if err != nil {
		t.Fatal(err)
	}
	review := addReview(t, s, "p", dev.Tid)
	claim(t, s, "p", "s-dev", dev.Tid)
	claim(t, s, "p", "s-rev", review.Tid)
	runCheck(t, s, "p", "s-rev", review.Tid, dev.Checks[0], 0)

	if _, err := coord.Done(s, coord.DoneInput{Project: "p", Session: "s-rev", Task: review.Tid}); err == nil {
		t.Fatalf("completion passed with %q unrun", dev.Checks[1])
	} else if !strings.Contains(err.Error(), dev.Checks[1]) {
		t.Fatalf("refusal %q does not name the unrun check %q", err, dev.Checks[1])
	}
}

// TestDoneRequiresADifferentSession checks independence at the gate rather than
// trusting the binding layer for it. Through fs this state cannot arise — one
// identity holds one task — so the row is written directly: a harness that reused an
// identity must be refused here, not three layers down.
func TestDoneRequiresADifferentSession(t *testing.T) {
	s, _ := open(t)
	dev := add(t, s, "p")
	review := addReview(t, s, "p", dev.Tid)
	claim(t, s, "p", "s-same", review.Tid)
	if err := s.PutClaim(memory.Scope("p"), dev.Tid, "s-same", 1, ""); err != nil {
		t.Fatalf("forge the reused identity's claim: %v", err)
	}
	runCheck(t, s, "p", "s-same", review.Tid, dev.Checks[0], 0)

	_, err := coord.Done(s, coord.DoneInput{Project: "p", Session: "s-same", Task: review.Tid})
	if err == nil {
		t.Fatal("one session developed and reviewed the same work")
	}
	if !strings.Contains(err.Error(), "different session") {
		t.Fatalf("refusal %q does not say the reviewer must be a different session", err)
	}
}

// TestDonePassesOnAPassingIndependentCheckSet is the only case that completes
// anything: the reviewer ran every declared check, each exited zero, and the record
// keeps the command, the exit code and the session.
func TestDonePassesOnAPassingIndependentCheckSet(t *testing.T) {
	s, dev, review := reviewFixture(t)
	runCheck(t, s, "p", "s-rev", review.Tid, dev.Checks[0], 0)
	slotPass(t, s, "p", "s-rev", review.Tid, fixtureDigest)

	result, err := coord.Done(s, coord.DoneInput{Project: "p", Session: "s-rev", Task: review.Tid})
	if err != nil {
		t.Fatalf("done: %v", err)
	}
	if result.Dev != dev.Tid || result.Review != review.Tid {
		t.Fatalf("result = %+v, want both tasks named", result)
	}
	if len(result.Checks) != 1 || result.Checks[0].Command != dev.Checks[0] ||
		result.Checks[0].Exit != 0 || result.Checks[0].Session != "s-rev" {
		t.Fatalf("checks = %+v, want the exact command, exit and reviewer session", result.Checks)
	}
	// Both rows are closed, and stay closed: completion is terminal.
	rs := rows(t, s, "p")
	for _, r := range rs {
		if r.Kind == memory.KindTask && (r.Task() == dev.Tid || r.Task() == review.Tid) && !r.Closed {
			t.Fatalf("task %s is not closed after completion", r.Task())
		}
	}
	if _, err := coord.Done(s, coord.DoneInput{Project: "p", Session: "s-rev", Task: review.Tid}); err == nil {
		t.Fatal("a completed task was completed again; it must never be reopened")
	}
	seedLaunch(t, s, "p", dev.Tid, "s-fresh")
	if _, err := coord.Claim(s, coord.ClaimInput{Project: "p", Session: "s-fresh", Task: dev.Tid}); err == nil {
		t.Fatal("a closed task was claimable")
	}
}

// TestDoneRerunsTheNewestResult: a reviewer that ran a check, fixed the cause and
// re-ran it reports the rerun, not the first failure.
func TestDoneRerunsTheNewestResult(t *testing.T) {
	s, _ := open(t)
	dev, err := coord.Add(s, coord.AddInput{
		NoSpec: noSpecFixture, Project: "p", Goal: "rerun", Checks: []string{"flake"}})
	if err != nil {
		t.Fatal(err)
	}
	review2 := addReview(t, s, "p", dev.Tid)
	claim(t, s, "p", "s-dev2", dev.Tid)
	devDone(t, s, "p", "s-dev2", dev.Tid)
	claim(t, s, "p", "s-rev2", review2.Tid)
	runCheck(t, s, "p", "s-rev2", review2.Tid, dev.Checks[0], 1)
	runCheck(t, s, "p", "s-rev2", review2.Tid, dev.Checks[0], 0)
	slotPass(t, s, "p", "s-rev2", review2.Tid, fixtureDigest)

	if _, err := coord.Done(s, coord.DoneInput{Project: "p", Session: "s-rev2", Task: review2.Tid}); err != nil {
		t.Fatalf("the newest run was not the one the gate read: %v", err)
	}
}

// assertOpen fails unless a task is still open.
func assertOpen(t *testing.T, s *memory.Store, tid string) {
	t.Helper()
	for _, r := range rows(t, s, "p") {
		if r.Kind == memory.KindTask && r.Task() == tid {
			if r.Closed {
				t.Fatalf("task %s was closed by a refusal", tid)
			}
			return
		}
	}
	t.Fatalf("no task row for %s", tid)
}
