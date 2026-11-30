package coord_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/flagship-dev/flagship/internal/coord"
	"github.com/flagship-dev/flagship/internal/memory"
)

// fakeLauncher records what fs asked it to start and answers Status from a map,
// so a test can say "this agent is still working" without a terminal.
type fakeLauncher struct {
	started  []coord.LaunchSpec
	status   map[string]string // pane -> working|idle; absent means gone
	closed   []string
	startErr error
	listErr  error
	onStart  func(coord.LaunchSpec, string) // what the prompted agent does, if anything
	prompts  map[string]string              // agent name → the work it was handed
}

func (f *fakeLauncher) Start(spec coord.LaunchSpec) (coord.Handle, error) {
	if f.startErr != nil {
		return coord.Handle{}, f.startErr
	}
	f.started = append(f.started, spec)
	if f.prompts == nil {
		f.prompts = map[string]string{}
	}
	pane := "pane-" + spec.Name
	if f.status == nil {
		f.status = map[string]string{}
	}
	if _, ok := f.status[pane]; !ok {
		f.status[pane] = coord.StatusWorking
	}
	return coord.Handle{Pane: pane, Name: spec.Name, Dir: spec.Dir}, nil
}

// Prompt is where a fake agent does its work: the record is supposed to be written
// before this call, so a fixture that acts here acts after the launch row exists.
func (f *fakeLauncher) Prompt(h coord.Handle, prompt string) error {
	if f.prompts == nil {
		f.prompts = map[string]string{}
	}
	f.prompts[h.Name] = prompt
	if f.onStart != nil {
		for _, spec := range f.started {
			if spec.Name == h.Name {
				f.onStart(spec, prompt)
			}
		}
	}
	return nil
}

// prompt is what the nth started agent was handed.
func (f *fakeLauncher) prompt(n int) string {
	if n >= len(f.started) {
		return ""
	}
	return f.prompts[f.started[n].Name]
}

func (f *fakeLauncher) List() (map[string]string, error) {
	if f.listErr != nil {
		return nil, f.listErr
	}
	out := map[string]string{}
	for pane, st := range f.status {
		out[pane] = st
	}
	return out, nil
}

func (f *fakeLauncher) Close(h coord.Handle) error {
	f.closed = append(f.closed, h.Pane)
	delete(f.status, h.Pane)
	return nil
}

// launchRows counts the launch records in a project.
func launchRows(t *testing.T, s *memory.Store, project string) []memory.Row {
	t.Helper()
	var out []memory.Row
	for _, r := range rows(t, s, project) {
		if r.Kind == memory.KindLaunch {
			out = append(out, r)
		}
	}
	return out
}

// TestTheLaunchRowExistsBeforeThePrompt: fs records the launch before it hands the
// agent the work. The other order looked fine and failed in the first real round —
// the prompt call blocks until the agent finishes its turn, so a round that ends
// inside that turn closes before its own launch row is written, and the close then
// finds nothing to remove.
func TestTheLaunchRowExistsBeforeThePrompt(t *testing.T) {
	s, _ := open(t)
	task := add(t, s, "p")
	fake := &fakeLauncher{}
	seen := -1
	fake.onStart = func(coord.LaunchSpec, string) {
		seen = len(launchRows(t, s, "p"))
	}

	if _, err := coord.Dispatch(s, coord.DispatchInput{
		Project: "p", Task: task.Tid, Dir: t.TempDir(),
	}, fake); err != nil {
		t.Fatalf("dispatch: %v", err)
	}
	if seen != 1 {
		t.Errorf("%d launch rows when the prompt was delivered, want 1: the record is written before the work it describes", seen)
	}
}

// TestDispatchStartsOneAgentAndRecordsIt: fs chooses the identity, hands it over in
// the prompt, and records what it started — because closing a pane is only safe
// when there is a record that fs opened it.
func TestDispatchStartsOneAgentAndRecordsIt(t *testing.T) {
	s, _ := open(t)
	task := add(t, s, "p")
	fake := &fakeLauncher{}

	got, err := coord.Dispatch(s, coord.DispatchInput{Project: "p", Task: task.Tid, Kind: "pi", Dir: t.TempDir()}, fake)
	if err != nil {
		t.Fatalf("dispatch: %v", err)
	}
	if len(fake.started) != 1 {
		t.Fatalf("started %d agents, want 1", len(fake.started))
	}
	if !strings.Contains(fake.prompt(0), "--session "+got.Session+" --task "+task.Tid) {
		t.Errorf("prompt does not hand over the identity:\n%s", fake.prompt(0))
	}
	if !strings.Contains(fake.prompt(0), "fs claim") || !strings.Contains(fake.prompt(0), "fs report") {
		t.Errorf("prompt does not say how to claim and report:\n%s", fake.prompt(0))
	}
	// The handover is refused until the review task exists, so the prompt asks for
	// the review task before the dev-done, not after it.
	prompt := fake.prompt(0)
	addReviewAt := strings.Index(prompt, "--review-of "+task.Tid)
	devDoneAt := strings.Index(prompt, "--state dev-done")
	if addReviewAt < 0 || devDoneAt < 0 || addReviewAt > devDoneAt {
		t.Errorf("prompt does not create the review task before the dev-done:\n%s", prompt)
	}
	// The order is derived, not recited: the first thing the prompt says is to ask
	// the planner, and it says the list below is not a second order to follow.
	planAt := strings.Index(prompt, "fs plan --project p --session "+got.Session)
	claimAt := strings.Index(prompt, "fs claim")
	if planAt < 0 || claimAt < 0 || planAt > claimAt {
		t.Errorf("prompt does not ask the plan before naming the verbs:\n%s", prompt)
	}
	if !strings.Contains(prompt, "never two steps from one answer") {
		t.Errorf("prompt does not forbid taking two steps from one plan:\n%s", prompt)
	}
	if !strings.Contains(prompt, "--state dev-done --digest") {
		t.Errorf("dev prompt does not carry the digest a dev-done needs:\n%s", prompt)
	}
	recs := launchRows(t, s, "p")
	if len(recs) != 1 {
		t.Fatalf("launch records = %d, want 1", len(recs))
	}
	if want := memory.LaunchKey(task.Tid, got.Session); recs[0].OriginID != want {
		t.Errorf("launch key = %q, want %q", recs[0].OriginID, want)
	}
	if !strings.Contains(recs[0].Extra, got.Pane) {
		t.Errorf("launch record does not name the pane: %s", recs[0].Extra)
	}
}

// TestDispatchRefusesWhatItMustNotStart: every refusal happens before a process
// exists, so a mistake cannot leave an orphan pane behind.
func TestDispatchRefusesWhatItMustNotStart(t *testing.T) {
	s, _ := open(t)
	task := add(t, s, "p")
	claim(t, s, "p", "s-1", task.Tid)

	if _, err := coord.Dispatch(s, coord.DispatchInput{Project: "p", Task: task.Tid}, &fakeLauncher{}); err == nil {
		t.Error("dispatched a task that is already held")
	} else if !strings.Contains(err.Error(), "already being worked on") {
		t.Errorf("refusal = %v, want the holder named", err)
	}

	other := add(t, s, "p")
	if _, err := coord.Dispatch(s, coord.DispatchInput{Project: "p", Task: other.Tid}, &fakeLauncher{}); err == nil {
		t.Error("dispatched a task that records no path")
	} else if !strings.Contains(err.Error(), "records no path") {
		t.Errorf("refusal = %v, want the missing path named", err)
	}
}

// TestDispatchRefusalLeavesNoRecord: a launcher that cannot start must not be
// retried and must not leave a launch record claiming it did.
func TestDispatchRefusalLeavesNoRecord(t *testing.T) {
	s, now := open(t)
	task, err := coord.Add(s, coord.AddInput{
		NoSpec: noSpecFixture, Project: "p", Goal: "g", Checks: []string{"true"}, Path: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	_ = now
	fake := &fakeLauncher{startErr: errLauncher{}}
	if _, err := coord.Dispatch(s, coord.DispatchInput{Project: "p", Task: task.Tid}, fake); err == nil {
		t.Fatal("a failing launcher was not reported")
	}
	if len(launchRows(t, s, "p")) != 0 {
		t.Error("a failed launch wrote a record")
	}
	if len(fake.started) != 0 {
		t.Error("the launcher was asked twice")
	}
}

type errLauncher struct{}

func (errLauncher) Error() string { return "no such launcher" }

// TestDispatchPinsTheStore: a pane inherits the launcher's environment, not the
// caller's, so the prompt must name the store fs is reading. Without it fs starts an
// agent that claims in a different store and the round never begins.
func TestDispatchPinsTheStore(t *testing.T) {
	s, _ := open(t)
	task := add(t, s, "p")
	fake := &fakeLauncher{}
	if _, err := coord.Dispatch(s, coord.DispatchInput{Project: "p", Task: task.Tid, Dir: t.TempDir()}, fake); err != nil {
		t.Fatalf("dispatch: %v", err)
	}
	if !strings.Contains(fake.prompt(0), "MEMSTORE_DB="+s.Path()) {
		t.Errorf("prompt does not pin the store %q:\n%s", s.Path(), fake.prompt(0))
	}
}

// TestDispatchRefusesASecondLaunch: a dispatch that runs twice — a double click, a
// retried command — must not put two agents on one task. The first agent may not
// have claimed yet, and after its lease lapses it may merely be silent, so the
// launcher is asked. Only a gone process frees the task.
func TestDispatchRefusesASecondLaunch(t *testing.T) {
	s, now := open(t)
	task := add(t, s, "p")
	fake := &fakeLauncher{}
	first, err := coord.Dispatch(s, coord.DispatchInput{Project: "p", Task: task.Tid, Dir: t.TempDir()}, fake)
	if err != nil {
		t.Fatalf("dispatch: %v", err)
	}
	if _, err := coord.Dispatch(s, coord.DispatchInput{Project: "p", Task: task.Tid, Dir: t.TempDir()}, fake); err == nil {
		t.Fatal("dispatched the same task twice while the first agent is running")
	}

	// Silence is not death: a lapsed lease with a live process still refuses.
	*now = now.Add(2 * memory.DefaultTTL)
	if _, err := coord.Dispatch(s, coord.DispatchInput{Project: "p", Task: task.Tid, Dir: t.TempDir()}, fake); err == nil {
		t.Fatal("dispatched over an agent whose lease lapsed but whose process is alive")
	}

	// A process that is gone frees the task: that is the recovery path.
	delete(fake.status, first.Pane)
	if _, err := coord.Dispatch(s, coord.DispatchInput{Project: "p", Task: task.Tid, Dir: t.TempDir()}, fake); err != nil {
		t.Fatalf("re-dispatch after the agent died: %v", err)
	}
}

// TestDispatchRefusesWhenItCannotSee: if the launcher cannot answer, fs does not
// guess. Starting a second agent for a task that might already have one is worse
// than refusing.
func TestDispatchRefusesWhenItCannotSee(t *testing.T) {
	s, _ := open(t)
	task := add(t, s, "p")
	fake := &fakeLauncher{}
	if _, err := coord.Dispatch(s, coord.DispatchInput{Project: "p", Task: task.Tid, Dir: t.TempDir()}, fake); err != nil {
		t.Fatalf("dispatch: %v", err)
	}
	fake.listErr = errLauncher{}
	if _, err := coord.Dispatch(s, coord.DispatchInput{Project: "p", Task: task.Tid, Dir: t.TempDir()}, fake); err == nil {
		t.Fatal("dispatched while the launcher was unreadable")
	}
	if len(fake.started) != 1 {
		t.Errorf("started %d agents, want 1", len(fake.started))
	}
}

// TestDispatchAsksAReviewerForChecks: a review's prompt names every declared check
// and requires the exit code, because fs's gate accepts nothing less.
func TestDispatchAsksAReviewerForChecks(t *testing.T) {
	s, _ := open(t)
	dev := add(t, s, "p")
	review := addReview(t, s, "p", dev.Tid)
	fake := &fakeLauncher{}
	if _, err := coord.Dispatch(s, coord.DispatchInput{Project: "p", Task: review.Tid, Dir: t.TempDir()}, fake); err != nil {
		t.Fatalf("dispatch review: %v", err)
	}
	prompt := fake.prompt(0)
	for _, want := range []string{"independent reviewer", dev.Checks[0], "--role review", "--exit", "--digest", "not trust the task text", "not the developer's checkout"} {
		if !strings.Contains(prompt, want) {
			t.Errorf("reviewer prompt is missing %q:\n%s", want, prompt)
		}
	}
	// The three questions the close asks are in the prompt, one line each, matched
	// to the three slots: a reviewer that has to discover them from a refusal has
	// already wasted the round.
	for _, want := range []string{
		"spec        are the specs honoured?", "--slot spec --none",
		"tests       are the code and tests good?", "touched code without a test",
		"regression  did this change break anything?", "the project's end-to-end suite",
	} {
		if !strings.Contains(prompt, want) {
			t.Errorf("reviewer prompt does not carry the slot protocol line %q:\n%s", want, prompt)
		}
	}
	// The hints are project-neutral: fs serves every project, so it must not name a
	// script or a Go command that the project under review may not have.
	for _, unwanted := range []string{"scripts/changed-needs-test.sh", "go test -race"} {
		if strings.Contains(prompt, unwanted) {
			t.Errorf("reviewer prompt carries this repo's own command %q:\n%s", unwanted, prompt)
		}
	}
}

// TestDispatchRefusesAReviewInTheDeveloperCheckout: the separate checkout is a fact
// of the dispatch call, so fs asks it there — before an agent exists, where the
// refusal costs a dispatch instead of a finished review the gate then will not
// close. The message names both paths and the command that makes a worktree. A
// checkout of its own starts the review, a development task's own dispatch is
// unchanged, and a development row with no recorded path refuses nothing.
func TestDispatchRefusesAReviewInTheDeveloperCheckout(t *testing.T) {
	s, _ := open(t)
	checkout := t.TempDir()
	dev, err := coord.Add(s, coord.AddInput{
		NoSpec: noSpecFixture, Project: "p", Goal: "g", Checks: []string{"true"}, Path: checkout})
	if err != nil {
		t.Fatal(err)
	}
	review := addReview(t, s, "p", dev.Tid)
	fake := &fakeLauncher{}

	if _, err := coord.Dispatch(s, coord.DispatchInput{Project: "p", Task: review.Tid, Dir: checkout}, fake); err == nil {
		t.Fatal("dispatched a review into the developer's checkout")
	} else {
		for _, want := range []string{checkout, dev.Tid, "git worktree add"} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("refusal = %v, want %q named", err, want)
			}
		}
	}
	if len(fake.started) != 0 {
		t.Errorf("started %d agents for a refused dispatch, want 0", len(fake.started))
	}
	if len(launchRows(t, s, "p")) != 0 {
		t.Error("a refused dispatch wrote a launch record")
	}

	// A worktree of its own is where the review belongs: it starts, and the launch
	// record names the directory it was started in.
	worktree := t.TempDir()
	started, err := coord.Dispatch(s, coord.DispatchInput{Project: "p", Task: review.Tid, Dir: worktree}, fake)
	if err != nil {
		t.Fatalf("dispatch into a worktree: %v", err)
	}
	if started.Dir != worktree {
		t.Errorf("launch dir = %q, want %q", started.Dir, worktree)
	}
	if len(launchRows(t, s, "p")) != 1 {
		t.Errorf("launch records = %d, want 1", len(launchRows(t, s, "p")))
	}

	// The developer's own dispatch is unchanged: it works where the work is.
	devLaunch := &fakeLauncher{}
	if _, err := coord.Dispatch(s, coord.DispatchInput{Project: "p", Task: dev.Tid, Dir: checkout}, devLaunch); err != nil {
		t.Fatalf("dispatch of the development task: %v", err)
	}
	if !strings.Contains(devLaunch.prompt(0), "fs dispatch --project p --task <the review task id> --worktree") {
		t.Errorf("the developer's prompt does not say to dispatch the review with --worktree:\n%s", devLaunch.prompt(0))
	}

	// A development row from before paths were recorded: there is no fact to compare.
	bare := add(t, s, "q")
	bareReview := addReview(t, s, "q", bare.Tid)
	if _, err := coord.Dispatch(s, coord.DispatchInput{Project: "q", Task: bareReview.Tid, Dir: t.TempDir()}, &fakeLauncher{}); err != nil {
		t.Fatalf("a review of a development task with no recorded path was refused: %v", err)
	}
}

// TestReapClosesOnlyFinishedRounds: the round is over when the task closed, the
// reviewer recorded its verdict, or the lease lapsed. A working agent is never
// closed, and a launch fs cannot see is kept rather than killed.
func TestReapClosesOnlyFinishedRounds(t *testing.T) {
	s, _ := open(t)
	fake := &fakeLauncher{}

	// fs starts a reviewer; it passes its checks and closes the task.
	dev := add(t, s, "p")
	review := addReview(t, s, "p", dev.Tid)
	claim(t, s, "p", "s-dev", dev.Tid)
	devDone(t, s, "p", "s-dev", dev.Tid)
	started, err := coord.Dispatch(s, coord.DispatchInput{Project: "p", Task: review.Tid, Dir: t.TempDir()}, fake)
	if err != nil {
		t.Fatalf("dispatch: %v", err)
	}
	if _, err := coord.Claim(s, coord.ClaimInput{Project: "p", Session: started.Session, Task: review.Tid}); err != nil {
		t.Fatal(err)
	}
	runCheck(t, s, "p", started.Session, review.Tid, dev.Checks[0], 0)
	slotPass(t, s, "p", started.Session, review.Tid, fixtureDigest)
	if _, err := coord.Done(s, coord.DoneInput{Project: "p", Session: started.Session, Task: review.Tid}); err != nil {
		t.Fatal(err)
	}
	fake.status[started.Pane] = coord.StatusIdle

	// A second launch, on a fresh task, whose agent is still working.
	busy := add(t, s, "p")
	busyLaunched, err := coord.Dispatch(s, coord.DispatchInput{Project: "p", Task: busy.Tid, Dir: t.TempDir()}, fake)
	if err != nil {
		t.Fatalf("dispatch busy: %v", err)
	}
	fake.status[busyLaunched.Pane] = coord.StatusWorking

	res, err := coord.Reap(s, coord.ReapInput{Project: "p"}, fake)
	if err != nil {
		t.Fatalf("reap: %v", err)
	}
	closed := map[string]string{}
	for _, c := range res.Closed {
		closed[c.Task] = c.Reason
	}
	if _, ok := closed[review.Tid]; !ok {
		t.Errorf("a closed task's agent was not closed: %+v", res)
	}
	if _, ok := closed[busy.Tid]; ok {
		t.Errorf("a working agent was closed: %+v", res)
	}
	kept := false
	for _, k := range res.Kept {
		if k.Task == busy.Tid && k.Reason == "still working" {
			kept = true
		}
	}
	if !kept {
		t.Errorf("the working agent was not reported as kept: %+v", res)
	}
}

// TestReapClosesALapsedRound: a session that stopped writing left a pane and no
// verdict; reap ends it, so a dead round does not sit in the pane list forever.
func TestReapClosesALapsedRound(t *testing.T) {
	s, now := open(t)
	task, err := coord.Add(s, coord.AddInput{
		NoSpec: noSpecFixture, Project: "p", Goal: "g", Checks: []string{"true"}, Path: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	fake := &fakeLauncher{}
	got, err := coord.Dispatch(s, coord.DispatchInput{Project: "p", Task: task.Tid}, fake)
	if err != nil {
		t.Fatal(err)
	}
	// The agent claims, then goes quiet past the lease without a verdict.
	if _, err := coord.Claim(s, coord.ClaimInput{Project: "p", Session: got.Session, Task: task.Tid}); err != nil {
		t.Fatal(err)
	}
	*now = now.Add(2 * memory.DefaultTTL)
	// The agent is idle: it stopped, which is what an expired lease plus an idle
	// pane means.
	fake.status[got.Pane] = coord.StatusIdle

	res, err := coord.Reap(s, coord.ReapInput{Project: "p"}, fake)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Closed) != 1 || res.Closed[0].Reason != "lease lapsed" {
		t.Fatalf("reap = %+v, want one close for a lapsed lease", res)
	}
	if len(fake.closed) != 1 {
		t.Errorf("launcher closed %d panes, want 1", len(fake.closed))
	}
}

// TestReapClosesAPaneTheLauncherNoLongerLists: a launcher can lose a handle
// (Orca does after a restart) while its process still runs. Reap must still ask
// the launcher to close it, or the reviewer outlives the round.
func TestReapClosesAPaneTheLauncherNoLongerLists(t *testing.T) {
	s, _ := open(t)
	task := add(t, s, "p")
	fake := &fakeLauncher{}
	got, err := coord.Dispatch(s, coord.DispatchInput{Project: "p", Task: task.Tid, Dir: t.TempDir()}, fake)
	if err != nil {
		t.Fatal(err)
	}
	delete(fake.status, got.Pane)

	res, err := coord.Reap(s, coord.ReapInput{Project: "p"}, fake)
	if err != nil {
		t.Fatal(err)
	}
	if len(fake.closed) != 1 || fake.closed[0] != got.Pane {
		t.Fatalf("launcher closed %v, want %s", fake.closed, got.Pane)
	}
	if len(res.Closed) != 1 || res.Closed[0].Reason != "agent gone" {
		t.Fatalf("reap = %+v, want one close for a pane the launcher stopped listing", res)
	}
}

// TestReapNeverTouchesAPaneFsDidNotOpen: no launch record, no close. The panes a
// human opened are the human's.
func TestReapNeverTouchesAPaneFsDidNotOpen(t *testing.T) {
	s, _ := open(t)
	task := add(t, s, "p")
	claim(t, s, "p", "s-human", task.Tid) // someone is working, by hand
	fake := &fakeLauncher{}
	res, err := coord.Reap(s, coord.ReapInput{Project: "p"}, fake)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Closed) != 0 || len(fake.closed) != 0 {
		t.Fatalf("reap closed a pane with no launch record: %+v", res)
	}
}

// TestReapClosesAReviewThatEndedInFeedback: a `fail` ends the round, and the pane
// goes with it once that report is no longer keeping the claim alive — a reviewer
// that just wrote its verdict is still writing its last words, so a live claim is
// respected first. The next round is a new dispatch, not the same pane.
func TestReapClosesAReviewThatEndedInFeedback(t *testing.T) {
	s, now := open(t)
	dev := add(t, s, "p")
	review := addReview(t, s, "p", dev.Tid)
	claim(t, s, "p", "s-dev", dev.Tid)
	fake := &fakeLauncher{}
	got, err := coord.Dispatch(s, coord.DispatchInput{Project: "p", Task: review.Tid, Dir: t.TempDir()}, fake)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := coord.Claim(s, coord.ClaimInput{Project: "p", Session: got.Session, Task: review.Tid}); err != nil {
		t.Fatal(err)
	}
	if _, err := coord.Report(s, coord.ReportInput{
		Project: "p", Session: got.Session, Task: review.Tid, Role: "review",
		State: "fail", Note: "the parser misses empty input",
	}); err != nil {
		t.Fatal(err)
	}
	fake.status[got.Pane] = coord.StatusIdle
	*now = now.Add(2 * memory.DefaultTTL) // the verdict's own write stopped keeping the claim alive

	res, err := coord.Reap(s, coord.ReapInput{Project: "p"}, fake)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Closed) != 1 || !strings.Contains(res.Closed[0].Reason, "fail") {
		t.Fatalf("reap = %+v, want one close with the verdict named", res)
	}
}

var _ = time.Now

// TestStatusTellsSilenceFromDeath: the lease says whether a session is writing, the
// launcher says whether its process exists. A lapsed lease with a live process is a
// slow agent, not a dead one, and a task fs never launched reads unknown rather than
// gone — fs judges only what it opened.
func TestStatusTellsSilenceFromDeath(t *testing.T) {
	s, now := open(t)
	fake := &fakeLauncher{}

	launched := add(t, s, "p")
	got, err := coord.Dispatch(s, coord.DispatchInput{Project: "p", Task: launched.Tid, Dir: t.TempDir()}, fake)
	if err != nil {
		t.Fatalf("dispatch: %v", err)
	}
	if _, err := coord.Claim(s, coord.ClaimInput{Project: "p", Session: got.Session, Task: launched.Tid}); err != nil {
		t.Fatal(err)
	}
	hand := add(t, s, "p") // a pane somebody opened by hand: no launch record

	*now = now.Add(2 * memory.DefaultTTL) // every lease lapses; both processes stay
	rep, err := coord.Status(s, coord.StatusInput{Project: "p", Launcher: fake})
	if err != nil {
		t.Fatalf("status: %v", err)
	}
	byTask := map[string]coord.TaskStatus{}
	for _, task := range rep.Projects[0].Tasks {
		byTask[task.Task] = task
	}
	if p := byTask[launched.Tid]; p.Process.Status != coord.ProcessWorking {
		t.Errorf("launched task process = %q, want working: the agent is alive though silent", p.Process.Status)
	}
	if byTask[launched.Tid].LeaseLive {
		t.Error("the lease should read lapsed")
	}
	if p := byTask[hand.Tid]; p.Process.Status != coord.ProcessUnknown {
		t.Errorf("hand-opened task process = %q, want unknown", p.Process.Status)
	}

	// The process really ended: now it reads gone.
	delete(fake.status, got.Pane)
	rep, err = coord.Status(s, coord.StatusInput{Project: "p", Launcher: fake})
	if err != nil {
		t.Fatalf("status: %v", err)
	}
	for _, task := range rep.Projects[0].Tasks {
		if task.Task == launched.Tid && task.Process.Status != coord.ProcessGone {
			t.Errorf("process = %q, want gone", task.Process.Status)
		}
	}
}

// TestStatusKeepsTheNewestCaller: a re-dispatch is a new launch, so status names
// the caller waiting for the round that is running now, not the one that asked
// first. A pane fs never opened has no caller at all.
func TestStatusKeepsTheNewestCaller(t *testing.T) {
	s, now := open(t)
	fake := &fakeLauncher{}
	task := add(t, s, "p")

	first, err := coord.Dispatch(s, coord.DispatchInput{Project: "p", Task: task.Tid,
		Dir: t.TempDir(), Caller: "w1:first"}, fake)
	if err != nil {
		t.Fatalf("first dispatch: %v", err)
	}
	if first.CallerPane != "w1:first" {
		t.Errorf("first result caller = %q, want w1:first", first.CallerPane)
	}
	delete(fake.status, first.Pane) // the agent died: a re-dispatch is allowed
	*now = now.Add(time.Second)     // a new launch, not an overwrite of the same key

	second, err := coord.Dispatch(s, coord.DispatchInput{Project: "p", Task: task.Tid,
		Dir: t.TempDir(), Caller: "w1:second"}, fake)
	if err != nil {
		t.Fatalf("re-dispatch: %v", err)
	}
	rep, err := coord.Status(s, coord.StatusInput{Project: "p", Launcher: fake})
	if err != nil {
		t.Fatalf("status: %v", err)
	}
	byTask := map[string]coord.TaskStatus{}
	for _, ts := range rep.Projects[0].Tasks {
		byTask[ts.Task] = ts
	}
	if got := byTask[task.Tid].Process.CallerPane; got != "w1:second" {
		t.Errorf("caller_pane = %q, want the newest caller %q", got, second.CallerPane)
	}
	hand := add(t, s, "p")
	rep, err = coord.Status(s, coord.StatusInput{Project: "p", Launcher: fake})
	if err != nil {
		t.Fatalf("status: %v", err)
	}
	for _, ts := range rep.Projects[0].Tasks {
		if ts.Task == hand.Tid && ts.Process.CallerPane != "" {
			t.Errorf("unlaunched task caller_pane = %q, want none", ts.Process.CallerPane)
		}
	}
}

// TestStatusWithoutALauncherStillAnswers: a read never fails closed. Without a
// launcher, or with one that errors, the process reads unknown and the rows still
// answer.
func TestStatusWithoutALauncherStillAnswers(t *testing.T) {
	s, _ := open(t)
	task := add(t, s, "p")
	fake := &fakeLauncher{}
	if _, err := coord.Dispatch(s, coord.DispatchInput{Project: "p", Task: task.Tid, Dir: t.TempDir()}, fake); err != nil {
		t.Fatalf("dispatch: %v", err)
	}

	rep, err := coord.Status(s, coord.StatusInput{Project: "p"})
	if err != nil {
		t.Fatalf("status with no launcher: %v", err)
	}
	if p := rep.Projects[0].Tasks[0].Process.Status; p != coord.ProcessUnknown {
		t.Errorf("process = %q, want unknown", p)
	}

	fake.listErr = errLauncher{}
	rep, err = coord.Status(s, coord.StatusInput{Project: "p", Launcher: fake})
	if err != nil {
		t.Fatalf("status with a broken launcher: %v", err)
	}
	if rep.ProcessWarning == "" {
		t.Error("a broken launcher was not reported as a warning")
	}
	if p := rep.Projects[0].Tasks[0].Process.Status; p != coord.ProcessUnknown {
		t.Errorf("process = %q, want unknown when the launcher cannot answer", p)
	}
}

// TestReapClosesAReviewerThatFailedThenPassedTheOthers: the failed question
// decided the round when it was written. Answers to the other two at the same
// tree do not reopen it, so a reviewer that then idles — its lease kept alive by
// its own writes — is closed, not left holding a round the plan calls needs-fix.
func TestReapClosesAReviewerThatFailedThenPassedTheOthers(t *testing.T) {
	s, _ := open(t)
	dev, err := coord.Add(s, coord.AddInput{
		Project: "p", Goal: "g", Checks: []string{"go test ./..."}, Spec: lockedDoc(t, "the rules")})
	if err != nil {
		t.Fatalf("add: %v", err)
	}
	review := addReview(t, s, "p", dev.Tid)
	claim(t, s, "p", "s-dev", dev.Tid)
	devDone(t, s, "p", "s-dev", dev.Tid)
	fake := &fakeLauncher{}
	got, err := coord.Dispatch(s, coord.DispatchInput{Project: "p", Task: review.Tid, Dir: t.TempDir()}, fake)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := coord.Claim(s, coord.ClaimInput{Project: "p", Session: got.Session, Task: review.Tid}); err != nil {
		t.Fatal(err)
	}
	// The spec question fails at the tree under review; tests and regression then
	// pass at that same tree.
	report(t, s, coord.ReportInput{
		Project: "p", Session: got.Session, Task: review.Tid, Role: "review",
		State: "fail", Slot: "spec", Digest: fixtureDigest, Note: "the rule is missing",
	})
	for _, slot := range []string{"tests", "regression"} {
		report(t, s, coord.ReportInput{
			Project: "p", Session: got.Session, Task: review.Tid, Role: "review",
			State: "pass", Slot: slot, Command: "check " + slot, Exit: exit(0), Digest: fixtureDigest,
		})
	}
	// The reviewer idles, and its own progress report keeps the claim live.
	report(t, s, coord.ReportInput{
		Project: "p", Session: got.Session, Task: review.Tid, State: "progress", Note: "waiting",
	})
	fake.status[got.Pane] = coord.StatusIdle

	res, err := coord.Reap(s, coord.ReapInput{Project: "p"}, fake)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Closed) != 1 || !strings.Contains(res.Closed[0].Reason, "fail") {
		t.Fatalf("reap = %+v, want one close with the failed question named", res)
	}
}

// TestReapKeepsAReviewerThatReclaimed: round 2 is the same session id claiming
// again after its lease lapsed. Its old `fail` is history — closing the pane then
// would kill the round that had just restarted, which is how a review gets burned.
func TestReapKeepsAReviewerThatReclaimed(t *testing.T) {
	s, now := open(t)
	dev := add(t, s, "p")
	review := addReview(t, s, "p", dev.Tid)
	claim(t, s, "p", "s-dev", dev.Tid)
	fake := &fakeLauncher{}
	got, err := coord.Dispatch(s, coord.DispatchInput{Project: "p", Task: review.Tid, Dir: t.TempDir()}, fake)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := coord.Claim(s, coord.ClaimInput{Project: "p", Session: got.Session, Task: review.Tid}); err != nil {
		t.Fatal(err)
	}
	if _, err := coord.Report(s, coord.ReportInput{
		Project: "p", Session: got.Session, Task: review.Tid, Role: "review",
		State: "fail", Note: "one check failed",
	}); err != nil {
		t.Fatal(err)
	}
	// The lease lapses, the same reviewer re-claims for round 2, and it is idle
	// between two checks.
	*now = now.Add(2 * memory.DefaultTTL)
	if _, err := coord.Claim(s, coord.ClaimInput{Project: "p", Session: got.Session, Task: review.Tid}); err != nil {
		t.Fatalf("re-claim: %v", err)
	}
	fake.status[got.Pane] = coord.StatusIdle

	res, err := coord.Reap(s, coord.ReapInput{Project: "p"}, fake)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range res.Closed {
		if c.Task == review.Tid {
			t.Fatalf("closed a reviewer that holds the round again: %+v", c)
		}
	}
}

// TestReapDoesNotReadACompletionRefusalAsAVerdict: the gate declining to close
// writes `refused`, not `fail`. That is not a verdict, so reap never ends the round
// on it; once the lease lapses the pane closes for the lease, with no verdict named.
func TestReapDoesNotReadACompletionRefusalAsAVerdict(t *testing.T) {
	s, now := open(t)
	dev := add(t, s, "p")
	review := addReview(t, s, "p", dev.Tid)
	claim(t, s, "p", "s-dev", dev.Tid)
	fake := &fakeLauncher{}
	got, err := coord.Dispatch(s, coord.DispatchInput{Project: "p", Task: review.Tid, Dir: t.TempDir()}, fake)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := coord.Claim(s, coord.ClaimInput{Project: "p", Session: got.Session, Task: review.Tid}); err != nil {
		t.Fatal(err)
	}
	// No run of the declared check: the gate refuses and records a refusal.
	if _, err := coord.Done(s, coord.DoneInput{Project: "p", Session: got.Session, Task: review.Tid}); err == nil {
		t.Fatal("completion passed with no reviewer-run check")
	}
	fake.status[got.Pane] = coord.StatusIdle
	*now = now.Add(2 * memory.DefaultTTL) // the refusal's own write no longer keeps the claim

	res, err := coord.Reap(s, coord.ReapInput{Project: "p"}, fake)
	if err != nil {
		t.Fatal(err)
	}
	var seen bool
	for _, c := range append(res.Closed, res.Kept...) {
		if c.Task != review.Tid {
			continue
		}
		seen = true
		if strings.Contains(c.Reason, "round ended") {
			t.Fatalf("a completion refusal was read as a verdict: %+v", c)
		}
	}
	if !seen {
		t.Fatalf("reap said nothing about the review: %+v", res)
	}
	assertOpen(t, s, review.Tid)
}

// TestDispatchPromptCarriesTheStandard: the design puts the task's standard in the
// prompt — the document and the criteria it covers, or the reason none governs the
// change — because a reviewer that has to ask the developer what the work was
// commissioned against is not independent. A review task inherits both, so the
// reviewer reads the same lines the developer did.
func TestDispatchPromptCarriesTheStandard(t *testing.T) {
	s, _ := open(t)
	doc := lockedDoc(t, "the rules")
	dev, err := coord.Add(s, coord.AddInput{
		Project: "p", Goal: "g", Checks: []string{"true"},
		Spec: doc, AC: []string{"AC1: the parser refuses empty input", "AC2: a lapse reads unknown"},
	})
	if err != nil {
		t.Fatalf("add: %v", err)
	}
	fake := &fakeLauncher{}
	if _, err := coord.Dispatch(s, coord.DispatchInput{Project: "p", Task: dev.Tid, Dir: t.TempDir()}, fake); err != nil {
		t.Fatalf("dispatch: %v", err)
	}
	devPrompt := fake.prompt(0)
	for _, want := range []string{doc, "AC1: the parser refuses empty input", "AC2: a lapse reads unknown"} {
		if !strings.Contains(devPrompt, want) {
			t.Errorf("development prompt does not carry %q:\n%s", want, devPrompt)
		}
	}

	// The review inherits the standard and the prompt says how the spec slot is
	// answered against it.
	claim(t, s, "p", "s-dev", dev.Tid)
	review := addReview(t, s, "p", dev.Tid)
	report(t, s, coord.ReportInput{
		Project: "p", Session: "s-dev", Task: dev.Tid, State: "dev-done",
		Digest: "abc1234", Note: "ready",
	})
	if _, err := coord.Dispatch(s, coord.DispatchInput{Project: "p", Task: review.Tid, Dir: t.TempDir()}, fake); err != nil {
		t.Fatalf("dispatch the review: %v", err)
	}
	revPrompt := fake.prompt(1)
	if !strings.Contains(revPrompt, doc) || !strings.Contains(revPrompt, "AC2: a lapse reads unknown") {
		t.Errorf("review prompt does not carry the inherited standard:\n%s", revPrompt)
	}
	if !strings.Contains(revPrompt, "Answer the spec slot against that document") {
		t.Errorf("review prompt does not say how the spec slot is answered:\n%s", revPrompt)
	}

	// A task with no governing document says so, in the same place, so a reviewer
	// does not go looking for one.
	bare := add(t, s, "q")
	if _, err := coord.Dispatch(s, coord.DispatchInput{Project: "q", Task: bare.Tid, Dir: t.TempDir()}, fake); err != nil {
		t.Fatalf("dispatch: %v", err)
	}
	if barePrompt := fake.prompt(2); !strings.Contains(barePrompt, noSpecFixture) {
		t.Errorf("prompt does not carry the reason no document governs the change:\n%s", barePrompt)
	}
}

// TestDispatchPromptCarriesTheWorkUnderReview: a reviewer is handed the work it is
// judging and the tree it judges — the goal from the development task, the commit
// the developer finished, and, from round two, the previous verdict verbatim. None
// of it is the developer's own account: the design puts a fixed field list in the
// prompt, never a conclusion someone else reached.
func TestDispatchPromptCarriesTheWorkUnderReview(t *testing.T) {
	s, now := open(t)
	dev, err := coord.Add(s, coord.AddInput{
		Project: "p", Goal: "make the parser refuse empty input", Checks: []string{"true"},
		Spec: lockedDoc(t, "rules"), AC: []string{"AC1: empty input is refused"},
	})
	if err != nil {
		t.Fatalf("add: %v", err)
	}
	claim(t, s, "p", "s-dev", dev.Tid)
	review := addReview(t, s, "p", dev.Tid)
	report(t, s, coord.ReportInput{
		Project: "p", Session: "s-dev", Task: dev.Tid, State: "dev-done",
		Digest: "aaa1111", Note: "the developer's own conclusion, not evidence",
	})
	fake := &fakeLauncher{}
	first, err := coord.Dispatch(s, coord.DispatchInput{Project: "p", Task: review.Tid, Dir: t.TempDir()}, fake)
	if err != nil {
		t.Fatalf("dispatch: %v", err)
	}
	prompt := fake.prompt(0)
	for _, want := range []string{"make the parser refuse empty input", "The tree under review is aaa1111"} {
		if !strings.Contains(prompt, want) {
			t.Errorf("review prompt does not carry %q:\n%s", want, prompt)
		}
	}
	if strings.Contains(prompt, "the developer's own conclusion") {
		t.Errorf("review prompt quotes the developer's conclusion:\n%s", prompt)
	}

	// Round two: the verdict the last round ended on, in the reviewer's own words.
	claim(t, s, "p", first.Session, review.Tid)
	report(t, s, coord.ReportInput{
		Project: "p", Session: first.Session, Task: review.Tid, Role: "review",
		State: "fail", Slot: "tests", Command: "true", Exit: exit(1), Digest: "aaa1111",
		Note: "the parser still accepts empty input; refuse it at the head of parse()",
	})
	*now = now.Add(2 * memory.DefaultTTL)
	claim(t, s, "p", "s-dev", dev.Tid)
	report(t, s, coord.ReportInput{
		Project: "p", Session: "s-dev", Task: dev.Tid, State: "dev-done",
		Digest: "bbb2222", Note: "fixed, trust me",
	})
	fake.status = map[string]string{}
	if _, err := coord.Dispatch(s, coord.DispatchInput{Project: "p", Task: review.Tid, Dir: t.TempDir()}, fake); err != nil {
		t.Fatalf("re-dispatch: %v", err)
	}
	second := fake.prompt(len(fake.started) - 1)
	for _, want := range []string{
		"the parser still accepts empty input; refuse it at the head of parse()",
		"The previous round ended fail",
		"The tree under review is bbb2222",
		"git diff aaa1111..bbb2222",
	} {
		if !strings.Contains(second, want) {
			t.Errorf("round two's prompt does not carry %q:\n%s", want, second)
		}
	}
	if strings.Contains(second, "trust me") {
		t.Errorf("round two's prompt quotes the developer's note:\n%s", second)
	}
}

// TestDispatchPromptNamesTheRoundSFineCase: a developer that reports dev-done
// again without committing changes no tree, and a reviewer told to diff two equal
// commits would read an empty diff as a clean change. Say it plainly instead.
func TestDispatchPromptSaysWhenNoCommitChanged(t *testing.T) {
	s, now := open(t)
	dev := add(t, s, "p")
	claim(t, s, "p", "s-dev", dev.Tid)
	review := addReview(t, s, "p", dev.Tid)
	report(t, s, coord.ReportInput{Project: "p", Session: "s-dev", Task: dev.Tid, State: "dev-done", Digest: "aaa1111", Note: "ready"})
	fake := &fakeLauncher{}
	first, err := coord.Dispatch(s, coord.DispatchInput{Project: "p", Task: review.Tid, Dir: t.TempDir()}, fake)
	if err != nil {
		t.Fatalf("dispatch: %v", err)
	}
	claim(t, s, "p", first.Session, review.Tid)
	report(t, s, coord.ReportInput{
		Project: "p", Session: first.Session, Task: review.Tid, Role: "review",
		State: "fail", Slot: "tests", Command: "true", Exit: exit(1), Digest: "aaa1111", Note: "no test covers this",
	})
	*now = now.Add(2 * memory.DefaultTTL)
	claim(t, s, "p", "s-dev", dev.Tid)
	report(t, s, coord.ReportInput{Project: "p", Session: "s-dev", Task: dev.Tid, State: "dev-done", Digest: "aaa1111", Note: "reported again"})
	fake.status = map[string]string{}
	if _, err := coord.Dispatch(s, coord.DispatchInput{Project: "p", Task: review.Tid, Dir: t.TempDir()}, fake); err != nil {
		t.Fatalf("re-dispatch: %v", err)
	}
	second := fake.prompt(len(fake.started) - 1)
	if !strings.Contains(second, "no commit changed since") {
		t.Errorf("round two's prompt does not say the tree is unchanged:\n%s", second)
	}
	if strings.Contains(second, "git diff aaa1111..aaa1111") {
		t.Errorf("round two's prompt asks for a diff of a commit with itself:\n%s", second)
	}
}

// TestClaimRecordsTheTreeTheWorkStartsFrom: round one has no earlier round to
// diff against, so fs reads the checkout's HEAD as the work is claimed — the only
// moment the starting point is visible without asking the developer.
func TestClaimRecordsTheTreeTheWorkStartsFrom(t *testing.T) {
	gitEnv(t)
	repo, head := newRepo(t)
	s, now := open(t)
	dev := devTaskIn(t, s, "p", repo)
	claim(t, s, "p", "s-dev", dev.Tid)

	if got := memory.NewIndex(rows(t, s, "p")).ClaimBase(dev.Tid); got != head {
		t.Fatalf("the claim recorded base %q, want the checkout's HEAD %q", got, head)
	}

	// The reviewer of that work is told which two commits its change spans.
	review := addReview(t, s, "p", dev.Tid)
	report(t, s, coord.ReportInput{Project: "p", Session: "s-dev", Task: dev.Tid, State: "dev-done", Digest: head, Note: "ready"})
	fake := &fakeLauncher{}
	if _, err := coord.Dispatch(s, coord.DispatchInput{Project: "p", Task: review.Tid, Dir: t.TempDir()}, fake); err != nil {
		t.Fatalf("dispatch: %v", err)
	}
	if prompt := fake.prompt(0); !strings.Contains(prompt, "git diff "+head+".."+head) && !strings.Contains(prompt, "which is where this work started") {
		t.Errorf("round one's prompt names no change for a tree claimed and finished at the same commit:\n%s", prompt)
	}

	// A commit's worth of work later, the diff is the claim's tree to the dev-done's.
	if err := os.WriteFile(filepath.Join(repo, "second.txt"), []byte("two\n"), 0o644); err != nil {
		t.Fatalf("write: %v", err)
	}
	gitRun(t, repo, "add", "second.txt")
	gitRun(t, repo, "commit", "-q", "-m", "two")
	next := gitRun(t, repo, "rev-parse", "HEAD")
	report(t, s, coord.ReportInput{Project: "p", Session: "s-dev", Task: dev.Tid, State: "dev-done", Digest: next, Note: "the fix"})
	*now = now.Add(2 * memory.DefaultTTL) // the first launch's identity is derived from the clock
	fake.status = map[string]string{}
	if _, err := coord.Dispatch(s, coord.DispatchInput{Project: "p", Task: review.Tid, Dir: t.TempDir()}, fake); err != nil {
		t.Fatalf("re-dispatch: %v", err)
	}
	second := fake.prompt(len(fake.started) - 1)
	if !strings.Contains(second, "git diff "+head+".."+next) {
		t.Errorf("round two's prompt does not span the claim's tree to the new one:\n%s", second)
	}
}

// TestClaimRecordsNoBaseWithoutARepository: recording the base is best effort. A
// claim is the safety path, and a directory that is not a repository must cost it
// nothing — the round simply names no diff.
func TestClaimRecordsNoBaseWithoutARepository(t *testing.T) {
	s, _ := open(t)
	task, err := coord.Add(s, coord.AddInput{
		NoSpec: noSpecFixture, Project: "p", Goal: "g", Checks: []string{"true"}, Path: t.TempDir(),
	})
	if err != nil {
		t.Fatalf("add: %v", err)
	}
	claim(t, s, "p", "s-dev", task.Tid)
	if got := memory.NewIndex(rows(t, s, "p")).ClaimBase(task.Tid); got != "" {
		t.Fatalf("a claim in a directory that is not a repository recorded base %q, want none", got)
	}
}
