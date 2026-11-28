package coord_test

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/flagship-dev/flagship/internal/coord"
	"github.com/flagship-dev/flagship/internal/memory"
)

// plan asks the planner for one project's steps.
func plan(t *testing.T, s *memory.Store, in coord.StatusInput) coord.PlanReport {
	t.Helper()
	if in.Project == "" {
		in.Project = "p"
	}
	got, err := coord.Plan(s, in)
	if err != nil {
		t.Fatalf("plan: %v", err)
	}
	return got
}

// step is the one step for a task, and a failure when the plan has none: a task
// that appears on the board with no step is the silence the planner exists to end.
func step(t *testing.T, r coord.PlanReport, tid string) coord.PlanStep {
	t.Helper()
	for _, s := range r.Steps {
		if s.Task == tid {
			return s
		}
	}
	t.Fatalf("no plan step for %s: %+v", tid, r.Steps)
	return coord.PlanStep{}
}

// TestPlanDispatchesAnUnownedTask: nothing holds it, no agent is alive and no work
// is reported, so the one next command is a dispatch, with the directory named.
func TestPlanDispatchesAnUnownedTask(t *testing.T) {
	s, _ := open(t)
	task := add(t, s, "p")
	if _, err := coord.SetPath(s, coord.PathInput{Project: "p", Path: t.TempDir()}); err != nil {
		t.Fatalf("path: %v", err)
	}

	got := step(t, plan(t, s, coord.StatusInput{}), task.Tid)
	if got.State != coord.PlanUnowned {
		t.Fatalf("state = %q, want %q", got.State, coord.PlanUnowned)
	}
	if !strings.Contains(got.Command, "fs dispatch --project p --task "+task.Tid) {
		t.Errorf("command = %q, want a dispatch of the task", got.Command)
	}
	if got.Reason == "" {
		t.Error("no reason given for the step")
	}
}

// TestPlanWaitsForTheAgentItStarted: a pane fs launched is alive, so the step is to
// leave the task alone — the planner never puts a second agent on live work.
func TestPlanWaitsForTheAgentItStarted(t *testing.T) {
	s, _ := open(t)
	task := add(t, s, "p")
	fake := &fakeLauncher{}
	if _, err := coord.Dispatch(s, coord.DispatchInput{Project: "p", Task: task.Tid, Dir: t.TempDir()}, fake); err != nil {
		t.Fatalf("dispatch: %v", err)
	}

	got := step(t, plan(t, s, coord.StatusInput{Launcher: fake}), task.Tid)
	if got.State != coord.PlanWorking {
		t.Fatalf("state = %q, want %q", got.State, coord.PlanWorking)
	}
	if got.Command != "" {
		t.Errorf("command = %q, want none while an agent is alive", got.Command)
	}
}

// TestPlanWaitsForASessionFSDidNotLaunch: a live claim with no pane of fs's making
// is someone else's work. Dispatching over it would be two agents on one task.
func TestPlanWaitsForASessionFSDidNotLaunch(t *testing.T) {
	s, _ := open(t)
	task := add(t, s, "p")
	claim(t, s, "p", "s-by-hand", task.Tid)

	got := step(t, plan(t, s, coord.StatusInput{Launcher: &fakeLauncher{}}), task.Tid)
	if got.State != coord.PlanHeld {
		t.Fatalf("state = %q, want %q", got.State, coord.PlanHeld)
	}
	if !strings.Contains(got.Reason, "s-by-hand") {
		t.Errorf("reason = %q, want the holder named", got.Reason)
	}
}

// TestPlanAsksForTheReviewTask: reported done with no review task is a round that
// cannot advance, so the next command is the one that makes it advanceable. The row
// is written directly because fs no longer writes it — a dev-done is refused until
// the review task exists — so this is the plan for rounds from before that rule.
func TestPlanAsksForTheReviewTask(t *testing.T) {
	s, _ := open(t)
	task := add(t, s, "p")
	claim(t, s, "p", "s-dev", task.Tid)
	oldDevDone(t, s, "p", "s-dev", task.Tid)

	got := step(t, plan(t, s, coord.StatusInput{Launcher: &fakeLauncher{}}), task.Tid)
	if got.State != coord.PlanAwaitingRev {
		t.Fatalf("state = %q, want %q", got.State, coord.PlanAwaitingRev)
	}
	if !strings.Contains(got.Command, "--review-of "+task.Tid) {
		t.Errorf("command = %q, want the review task's --review-of", got.Command)
	}
}

// TestPlanSaysAReviewHasNotAnswered: the review task exists and the developer has
// reported, so the development task has nothing to run until the review answers.
func TestPlanSaysAReviewHasNotAnswered(t *testing.T) {
	s, _ := open(t)
	task := add(t, s, "p")
	claim(t, s, "p", "s-dev", task.Tid)
	addReview(t, s, "p", task.Tid)
	devDone(t, s, "p", "s-dev", task.Tid)

	got := step(t, plan(t, s, coord.StatusInput{Launcher: &fakeLauncher{}}), task.Tid)
	if got.State != coord.PlanReviewOpen {
		t.Fatalf("state = %q, want %q", got.State, coord.PlanReviewOpen)
	}
}

// TestPlanWillNotDispatchAReviewWithNoTree: a review cannot start before the
// developer names the tree, because the dispatch mints the checkout from it.
func TestPlanWillNotDispatchAReviewWithNoTree(t *testing.T) {
	s, _ := open(t)
	task := add(t, s, "p")
	claim(t, s, "p", "s-dev", task.Tid)
	reviewTask := addReview(t, s, "p", task.Tid)

	got := step(t, plan(t, s, coord.StatusInput{Launcher: &fakeLauncher{}}), reviewTask.Tid)
	if got.State != coord.PlanBlockedTree {
		t.Fatalf("state = %q, want %q", got.State, coord.PlanBlockedTree)
	}
	if got.Command != "" {
		t.Errorf("command = %q, want none: there is nothing to review yet", got.Command)
	}
}

// TestPlanDispatchesAReviewWhoseTreeIsRecorded: the handover named a tree and no
// reviewer is working it, so the next command mints the review checkout.
func TestPlanDispatchesAReviewWhoseTreeIsRecorded(t *testing.T) {
	s, _ := open(t)
	task := add(t, s, "p")
	claim(t, s, "p", "s-dev", task.Tid)
	reviewTask := addReview(t, s, "p", task.Tid)
	devDone(t, s, "p", "s-dev", task.Tid)

	got := step(t, plan(t, s, coord.StatusInput{Launcher: &fakeLauncher{}}), reviewTask.Tid)
	if got.State != coord.PlanReviewReady {
		t.Fatalf("state = %q, want %q", got.State, coord.PlanReviewReady)
	}
	if !strings.Contains(got.Command, "fs dispatch --project p --task "+reviewTask.Tid+" --worktree") {
		t.Errorf("command = %q, want a review dispatch with --worktree", got.Command)
	}
}

// TestPlanPointsAtTheCloseOnceTheQuestionsAreAnswered: the planner does not repeat
// the gate's arithmetic. Three answers at the tree means the gate decides, and the
// command it prints is the one that asks it.
func TestPlanPointsAtTheCloseOnceTheQuestionsAreAnswered(t *testing.T) {
	s, _ := open(t)
	task := add(t, s, "p")
	claim(t, s, "p", "s-dev", task.Tid)
	reviewTask := addReview(t, s, "p", task.Tid)
	devDone(t, s, "p", "s-dev", task.Tid)
	claim(t, s, "p", "s-rev", reviewTask.Tid)
	runCheck(t, s, "p", "s-rev", reviewTask.Tid, "go test ./...", 0)
	slotPass(t, s, "p", "s-rev", reviewTask.Tid, fixtureDigest)

	got := step(t, plan(t, s, coord.StatusInput{Launcher: &fakeLauncher{}}), reviewTask.Tid)
	if got.State != coord.PlanReadyToClose {
		t.Fatalf("state = %q, want %q", got.State, coord.PlanReadyToClose)
	}
	if !strings.Contains(got.Command, "fs done --project p --session s-rev --task "+reviewTask.Tid) {
		t.Errorf("command = %q, want the close", got.Command)
	}
}

// TestPlanNamesAFixAfterANegativeVerdict: a review that failed the round hands the
// work back to the developer, and the plan says so on the development task.
func TestPlanNamesAFixAfterANegativeVerdict(t *testing.T) {
	s, _ := open(t)
	task := add(t, s, "p")
	claim(t, s, "p", "s-dev", task.Tid)
	reviewTask := addReview(t, s, "p", task.Tid)
	devDone(t, s, "p", "s-dev", task.Tid)
	claim(t, s, "p", "s-rev", reviewTask.Tid)
	report(t, s, coord.ReportInput{
		Project: "p", Session: "s-rev", Task: reviewTask.Tid, Role: "review",
		State: "fail", Note: "the tests do not cover the new branch",
	})

	got := step(t, plan(t, s, coord.StatusInput{Launcher: &fakeLauncher{}}), task.Tid)
	if got.State != coord.PlanNeedsFix {
		t.Fatalf("state = %q, want %q", got.State, coord.PlanNeedsFix)
	}
	if !strings.Contains(got.Reason, "fail") {
		t.Errorf("reason = %q, want the verdict named", got.Reason)
	}
}

// TestPlanDispatchesASecondReviewRound: a fail answers the tree it judged. Once the
// developer reports a new dev-done, the verdict is history and the review goes out
// again — otherwise the developer waits on the review and the review waits on a fix
// that has been made, and a plan-driven loop stops with nothing to run.
func TestPlanDispatchesASecondReviewRound(t *testing.T) {
	s, now := open(t)
	task := add(t, s, "p")
	claim(t, s, "p", "s-dev", task.Tid)
	reviewTask := addReview(t, s, "p", task.Tid)
	report(t, s, coord.ReportInput{Project: "p", Session: "s-dev", Task: task.Tid, State: "dev-done", Digest: "aaa1111"})
	claim(t, s, "p", "s-rev", reviewTask.Tid)
	report(t, s, coord.ReportInput{
		Project: "p", Session: "s-rev", Task: reviewTask.Tid, Role: "review",
		State: "fail", Note: "the new branch is untested",
	})
	// Past the reviewer's lease: a live claim is never dispatched over, and the fix
	// takes longer than one.
	*now = now.Add(memory.DefaultTTL + time.Minute)
	claim(t, s, "p", "s-dev", task.Tid) // the fix took longer than a lease
	report(t, s, coord.ReportInput{Project: "p", Session: "s-dev", Task: task.Tid, State: "dev-done", Digest: "bbb2222"})

	got := plan(t, s, coord.StatusInput{Launcher: &fakeLauncher{}})
	if st := step(t, got, task.Tid); st.State != coord.PlanReviewOpen {
		t.Fatalf("development step = %q, want %q", st.State, coord.PlanReviewOpen)
	}
	st := step(t, got, reviewTask.Tid)
	if st.State != coord.PlanReviewReady {
		t.Fatalf("review step = %q, want %q: a fail on the old tree does not close the new one", st.State, coord.PlanReviewReady)
	}
	if !strings.Contains(st.Command, "--worktree") {
		t.Errorf("command = %q, want a review dispatch", st.Command)
	}
}

// TestPlanNeedsFixNamesTheWorkNotAWait: after a failed answer the next act is a
// fix and a commit, and no fs verb runs before it. The step prints no command
// because the dev-done digest does not exist yet, and its reason says so: a
// worker that read an empty command as "wait" kept its lease alive on a round
// that had already ended.
func TestPlanNeedsFixNamesTheWorkNotAWait(t *testing.T) {
	s, _ := open(t)
	dev, err := coord.Add(s, coord.AddInput{
		Project: "p", Goal: "g", Checks: []string{"go test ./..."}, Spec: lockedDoc(t, "the rules")})
	if err != nil {
		t.Fatalf("add: %v", err)
	}
	claim(t, s, "p", "s-dev", dev.Tid)
	reviewTask := addReview(t, s, "p", dev.Tid)
	devDone(t, s, "p", "s-dev", dev.Tid)
	claim(t, s, "p", "s-rev", reviewTask.Tid)
	report(t, s, coord.ReportInput{
		Project: "p", Session: "s-rev", Task: reviewTask.Tid, Role: "review",
		State: "fail", Slot: "spec", Digest: fixtureDigest, Note: "the rule is missing",
	})

	got := plan(t, s, coord.StatusInput{Launcher: &fakeLauncher{}})
	for _, tid := range []string{dev.Tid, reviewTask.Tid} {
		st := step(t, got, tid)
		if st.State != coord.PlanNeedsFix {
			t.Fatalf("%s: state = %q, want %q", tid, st.State, coord.PlanNeedsFix)
		}
		if st.Command != "" {
			t.Errorf("%s: command = %q, want none: the dev-done digest does not exist yet", tid, st.Command)
		}
		if !strings.Contains(st.Reason, "no fs verb runs") {
			t.Errorf("%s: reason = %q, want it to say no verb runs until the fix is committed", tid, st.Reason)
		}
	}
}

// TestPlanEndsTheRoundOnAFailedQuestion: the close refuses until all three questions
// pass, so a question answered fail ends the round. A plan that read only overall
// verdicts would leave the developer waiting on a review that has already answered.
func TestPlanEndsTheRoundOnAFailedQuestion(t *testing.T) {
	s, _ := open(t)
	task := add(t, s, "p")
	claim(t, s, "p", "s-dev", task.Tid)
	reviewTask := addReview(t, s, "p", task.Tid)
	devDone(t, s, "p", "s-dev", task.Tid)
	claim(t, s, "p", "s-rev", reviewTask.Tid)
	runCheck(t, s, "p", "s-rev", reviewTask.Tid, "go test ./...", 0)
	report(t, s, coord.ReportInput{
		Project: "p", Session: "s-rev", Task: reviewTask.Tid, Role: "review",
		State: "fail", Slot: "tests", Digest: fixtureDigest,
		Note: "the new branch has no test",
	})

	got := plan(t, s, coord.StatusInput{Launcher: &fakeLauncher{}})
	st := step(t, got, task.Tid)
	if st.State != coord.PlanNeedsFix {
		t.Fatalf("development step = %q, want %q", st.State, coord.PlanNeedsFix)
	}
	if !strings.Contains(st.Reason, "tests question") {
		t.Errorf("reason = %q, want the question named", st.Reason)
	}
	if st := step(t, got, reviewTask.Tid); st.State != coord.PlanNeedsFix {
		t.Fatalf("review step = %q, want %q", st.State, coord.PlanNeedsFix)
	}
}

// TestPlanDropsARefusalForAnOlderTree: a refusal answers the tree the gate looked
// at. After a new dev-done, the review goes out again rather than repeating a
// sentence about code that has been replaced.
func TestPlanDropsARefusalForAnOlderTree(t *testing.T) {
	s, now := open(t)
	task := add(t, s, "p")
	claim(t, s, "p", "s-dev", task.Tid)
	reviewTask := addReview(t, s, "p", task.Tid)
	report(t, s, coord.ReportInput{Project: "p", Session: "s-dev", Task: task.Tid, State: "dev-done", Digest: "aaa1111"})
	claim(t, s, "p", "s-rev", reviewTask.Tid)
	if _, err := coord.Done(s, coord.DoneInput{Project: "p", Session: "s-rev", Task: reviewTask.Tid}); err == nil {
		t.Fatal("done: want a refusal, got a close")
	}
	if st := step(t, plan(t, s, coord.StatusInput{Launcher: &fakeLauncher{}}), reviewTask.Tid); st.State != coord.PlanGateRefused {
		t.Fatalf("state = %q, want %q", st.State, coord.PlanGateRefused)
	}
	*now = now.Add(memory.DefaultTTL + time.Minute)
	claim(t, s, "p", "s-dev", task.Tid)
	report(t, s, coord.ReportInput{Project: "p", Session: "s-dev", Task: task.Tid, State: "dev-done", Digest: "bbb2222"})

	got := step(t, plan(t, s, coord.StatusInput{Launcher: &fakeLauncher{}}), reviewTask.Tid)
	if got.State != coord.PlanReviewReady {
		t.Fatalf("state = %q, want %q: the refusal was about the old tree", got.State, coord.PlanReviewReady)
	}
}

// TestPlanRepeatsTheGateRefusal: a close the gate declined is recorded, and the
// plan carries the reason forward instead of printing the same command again.
func TestPlanRepeatsTheGateRefusal(t *testing.T) {
	s, _ := open(t)
	task := add(t, s, "p")
	claim(t, s, "p", "s-dev", task.Tid)
	reviewTask := addReview(t, s, "p", task.Tid)
	devDone(t, s, "p", "s-dev", task.Tid)
	claim(t, s, "p", "s-rev", reviewTask.Tid)

	if _, err := coord.Done(s, coord.DoneInput{Project: "p", Session: "s-rev", Task: reviewTask.Tid}); err == nil {
		t.Fatal("done: want a refusal, got a close")
	}

	got := step(t, plan(t, s, coord.StatusInput{Launcher: &fakeLauncher{}}), reviewTask.Tid)
	if got.State != coord.PlanGateRefused {
		t.Fatalf("state = %q, want %q", got.State, coord.PlanGateRefused)
	}
	if !strings.Contains(got.Reason, "completion refused") {
		t.Errorf("reason = %q, want the gate's own words", got.Reason)
	}
}

// TestPlanNamesAMissingPath: a task with no recorded directory cannot be dispatched,
// and the plan says which fact is missing rather than printing a command that fails.
func TestPlanNamesAMissingPath(t *testing.T) {
	s, _ := open(t)
	task, err := coord.Add(s, coord.AddInput{
		NoSpec: noSpecFixture, Project: "p", Goal: "make the thing work", Checks: []string{"go test ./..."},
	})
	if err != nil {
		t.Fatalf("add: %v", err)
	}

	got := step(t, plan(t, s, coord.StatusInput{}), task.Tid)
	if got.State != coord.PlanNeedsPath {
		t.Fatalf("state = %q, want %q", got.State, coord.PlanNeedsPath)
	}
	if got.Command != "" {
		t.Errorf("command = %q, want none: fs does not invent a directory", got.Command)
	}
}

// TestPlanDoesNotGuessWhenTheLauncherIsBlind: an unreadable pane list is a question
// with no answer, and the answer to that is to wait, never to dispatch a second one.
func TestPlanDoesNotGuessWhenTheLauncherIsBlind(t *testing.T) {
	s, _ := open(t)
	task := add(t, s, "p")
	fake := &fakeLauncher{}
	if _, err := coord.Dispatch(s, coord.DispatchInput{Project: "p", Task: task.Tid, Dir: t.TempDir()}, fake); err != nil {
		t.Fatalf("dispatch: %v", err)
	}
	blind := &fakeLauncher{listErr: errors.New("herdr: no answer")}

	got := plan(t, s, coord.StatusInput{Launcher: blind})
	if got.Warning == "" {
		t.Error("no warning: a blind launcher is a fact the report carries")
	}
	if st := step(t, got, task.Tid); st.State != coord.PlanBlind {
		t.Fatalf("state = %q, want %q", st.State, coord.PlanBlind)
	}
}

// TestPlanLeavesAClosedTaskOut: a step for completed work would be a step that
// reopens it.
func TestPlanLeavesAClosedTaskOut(t *testing.T) {
	s, _ := open(t)
	task := add(t, s, "p")
	claim(t, s, "p", "s-dev", task.Tid)
	reviewTask := addReview(t, s, "p", task.Tid)
	devDone(t, s, "p", "s-dev", task.Tid)
	claim(t, s, "p", "s-rev", reviewTask.Tid)
	runCheck(t, s, "p", "s-rev", reviewTask.Tid, "go test ./...", 0)
	slotPass(t, s, "p", "s-rev", reviewTask.Tid, fixtureDigest)
	if _, err := coord.Done(s, coord.DoneInput{Project: "p", Session: "s-rev", Task: reviewTask.Tid}); err != nil {
		t.Fatalf("done: %v", err)
	}

	got := plan(t, s, coord.StatusInput{})
	if len(got.Steps) != 0 {
		t.Fatalf("steps = %+v, want none: the round is closed", got.Steps)
	}
}

// TestPlanForASessionIsItsOwnTask: a bound agent asks what it should do next and
// gets its own step, not the board. The other task is not in view at all.
func TestPlanForASessionIsItsOwnTask(t *testing.T) {
	s, _ := open(t)
	task := add(t, s, "p")
	other := add(t, s, "p")
	claim(t, s, "p", "s-dev", task.Tid)

	got := plan(t, s, coord.StatusInput{Session: "s-dev", Launcher: &fakeLauncher{}})
	if len(got.Steps) != 1 || got.Steps[0].Task != task.Tid {
		t.Fatalf("steps = %+v, want only %s", got.Steps, task.Tid)
	}
	for _, st := range got.Steps {
		if st.Task == other.Tid {
			t.Fatalf("the session's plan named another task: %+v", st)
		}
	}
	if got.Steps[0].Session != "s-dev" {
		t.Errorf("session = %q, want the caller's", got.Steps[0].Session)
	}
}

// TestPlanNamesWhatItCannotExplain: a review of a task that has no row at all is a
// set of rows with no rule to apply, and the plan says exactly that instead of
// guessing a step.
func TestPlanNamesWhatItCannotExplain(t *testing.T) {
	s, _ := open(t)
	const missing = "t-0000000000000001"
	const reviewTid = "t-0000000000000002"
	if err := s.PutTask(memory.Scope("p"), reviewTid, "review "+missing,
		`{"goal":"review `+missing+`","checks":["go test ./..."],"no_spec_reason":"fixture","parent_dev":"`+missing+`"}`); err != nil {
		t.Fatalf("put review task: %v", err)
	}

	got := plan(t, s, coord.StatusInput{Launcher: &fakeLauncher{}})
	st := step(t, got, reviewTid)
	if st.State != coord.PlanUnnamed {
		t.Fatalf("state = %q, want %q", st.State, coord.PlanUnnamed)
	}
	if !strings.Contains(st.Reason, missing) {
		t.Errorf("reason = %q, want the missing row named", st.Reason)
	}
}

// oldDevDone writes the handover fs used to accept before the review task was a
// precondition: a dev-done row on a development task with no review of it.
func oldDevDone(t *testing.T, s *memory.Store, project, session, task string) {
	t.Helper()
	ix := memory.NewIndex(rows(t, s, project))
	if err := s.PutEvent(memory.Scope(project), task, session, ix.MaxEvent(task, session)+1,
		"ready for review", `{"state":"dev-done","role":"dev","digest":"`+fixtureDigest+`"}`); err != nil {
		t.Fatalf("old dev-done: %v", err)
	}
}

// board is the plan as a caller sees it, with no project forced: the scope comes
// from the flags and the directory, exactly as the CLI decides it.
func board(t *testing.T, s *memory.Store, in coord.StatusInput) coord.PlanReport {
	t.Helper()
	got, err := coord.Plan(s, in)
	if err != nil {
		t.Fatalf("plan: %v", err)
	}
	return got
}

// twoTasks writes one unowned task in each of two projects, each with its own
// recorded directory, and returns the tasks.
func twoTasks(t *testing.T, s *memory.Store) (string, string, string, string) {
	t.Helper()
	base := t.TempDir()
	one, other := filepath.Join(base, "one"), filepath.Join(base, "two")
	for _, dir := range []string{one, other} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
	}
	a, b := add(t, s, "p"), add(t, s, "q")
	if _, err := coord.SetPath(s, coord.PathInput{Project: "p", Path: one}); err != nil {
		t.Fatalf("path p: %v", err)
	}
	if _, err := coord.SetPath(s, coord.PathInput{Project: "q", Path: other}); err != nil {
		t.Fatalf("path q: %v", err)
	}
	return a.Tid, b.Tid, one, other
}

// TestPlanAnswersForTheDirectoryYouStandIn: an agent inside a project's directory
// reads that project. The board is not the agent's business, and every step of it
// is a command it must not run.
func TestPlanAnswersForTheDirectoryYouStandIn(t *testing.T) {
	s, _ := open(t)
	mine, theirs, one, _ := twoTasks(t, s)

	got := board(t, s, coord.StatusInput{Cwd: filepath.Join(one, "sub", "dir")})
	if len(got.Steps) != 1 || got.Steps[0].Task != mine {
		t.Fatalf("steps = %+v, want only %s", got.Steps, mine)
	}
	for _, st := range got.Steps {
		if st.Task == theirs {
			t.Fatalf("a directory in p also answered for q: %+v", st)
		}
	}
}

// TestPlanShowsTheBoardWhenNoProjectClaimsTheDirectory: a directory that is no
// project's is not an error. It is the board, which is what a reader outside every
// repository is asking about.
func TestPlanShowsTheBoardWhenNoProjectClaimsTheDirectory(t *testing.T) {
	s, _ := open(t)
	mine, theirs, _, _ := twoTasks(t, s)

	got := board(t, s, coord.StatusInput{Cwd: t.TempDir()})
	if len(got.Steps) != 2 {
		t.Fatalf("steps = %+v, want both projects", got.Steps)
	}
	if got.Steps[0].Task != mine && got.Steps[1].Task != theirs {
		t.Fatalf("steps = %+v, want %s and %s", got.Steps, mine, theirs)
	}
}

// TestPlanAllWidensToTheBoardFromAnywhere: the board is one flag away, and the flag
// wins over the directory rather than being merged with it.
func TestPlanAllWidensToTheBoardFromAnywhere(t *testing.T) {
	s, _ := open(t)
	_, _, one, _ := twoTasks(t, s)

	if got := board(t, s, coord.StatusInput{Cwd: one, All: true}); len(got.Steps) != 2 {
		t.Fatalf("--all from inside p: steps = %+v, want both projects", got.Steps)
	}
}

// TestPlanTakesTheInnermostProject: projects nest, and the directory was named by
// the inner binding. A prefix that is long is not the answer; a prefix that names
// the directory is.
func TestPlanTakesTheInnermostProject(t *testing.T) {
	s, _ := open(t)
	base := t.TempDir()
	inner := filepath.Join(base, "inner")
	if err := os.MkdirAll(inner, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	outerTask, innerTask := add(t, s, "outer"), add(t, s, "inner")
	if _, err := coord.SetPath(s, coord.PathInput{Project: "outer", Path: base}); err != nil {
		t.Fatalf("path outer: %v", err)
	}
	if _, err := coord.SetPath(s, coord.PathInput{Project: "inner", Path: inner}); err != nil {
		t.Fatalf("path inner: %v", err)
	}

	got := board(t, s, coord.StatusInput{Cwd: inner})
	if len(got.Steps) != 1 || got.Steps[0].Task != innerTask.Tid {
		t.Fatalf("steps = %+v, want only the inner project's %s (not %s)", got.Steps, innerTask.Tid, outerTask.Tid)
	}
}

// TestPlanDoesNotMatchAPrefixThatIsNotADirectory: /x/sub is not the parent of
// /x/subway. A string prefix that stops inside a name names nothing.
func TestPlanDoesNotMatchAPrefixThatIsNotADirectory(t *testing.T) {
	s, _ := open(t)
	base := t.TempDir()
	named := filepath.Join(base, "sub")
	for _, dir := range []string{named, filepath.Join(base, "subway")} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
	}
	add(t, s, "p")
	add(t, s, "q")
	if _, err := coord.SetPath(s, coord.PathInput{Project: "p", Path: named}); err != nil {
		t.Fatalf("path p: %v", err)
	}

	got := board(t, s, coord.StatusInput{Cwd: filepath.Join(base, "subway")})
	if len(got.Steps) != 2 {
		t.Fatalf("steps = %+v, want the board: /x/subway is no part of /x/sub", got.Steps)
	}
}
