package coord

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/flagship-dev/flagship/internal/memory"
)

// Plan is the round as one function: given the rows, it says of every open task
// the one command that advances the round, or why there is nothing to run. It is
// the interface an agent uses instead of a numbered prompt, so two readers of the
// same rows cannot disagree about the next step the way a human mapping prose onto
// fields would.
//
// It is read-only. Nothing here writes, launches or guesses: the caller runs the
// command, then asks again — a second step taken from one read is a step taken on
// facts that have moved.
//
// Every branch reads typed, dated facts — a claim and its liveness, a dev-done
// digest, the existence of a review task, the three answers at that digest, a
// launch row, the launcher's pane list — and never a report's prose, which is
// where "dev-done" and "nothing" read alike. The precedence is fixed and
// first-match wins, so every task has exactly one step; a combination no branch
// names is reported as `unnamed` with its facts, never guessed.
func Plan(s *memory.Store, in StatusInput) (PlanReport, error) {
	if in.Session != "" {
		if err := memory.ValidID("session", in.Session); err != nil {
			return PlanReport{}, err
		}
	}
	if in.Project != "" {
		if err := memory.ValidProject(in.Project); err != nil {
			return PlanReport{}, err
		}
	}
	rows, err := s.AllRows()
	if err != nil {
		return PlanReport{}, err
	}
	ix := memory.NewIndex(rows)
	now := s.Now()
	scopes, only, err := planScope(rows, ix, in)
	if err != nil {
		return PlanReport{}, err
	}

	// The launcher is asked once, and its silence is a fact the plan carries: a
	// task whose pane cannot be seen is a task whose next step depends on an answer
	// nobody gave, which is exactly when guessing would start a second agent.
	var live map[string]string
	var blind string
	if in.Launcher != nil {
		if live, err = in.Launcher.List(); err != nil {
			live, blind = nil, "cannot see running agents: "+err.Error()
		}
	}
	launches := newestLaunches(rows)
	byScope := map[string][]memory.Row{}
	for _, r := range rows {
		byScope[r.Scope] = append(byScope[r.Scope], r)
	}

	out := PlanReport{Steps: []PlanStep{}, Warning: blind}
	for _, scope := range sortedKeys(scopes) {
		project, ok := memory.Project(scope)
		if !ok {
			continue
		}
		tasks := allTasks(byScope[scope])
		byTid := map[string]Task{}
		for _, t := range tasks {
			byTid[t.Tid] = t
		}
		dir := projectDir(byScope[scope])
		for _, t := range tasks {
			if t.done {
				continue
			}
			// A bound session plans its own task and nothing else; only is nil for
			// every wider view, which is a different fact from an empty set.
			if only != nil && !only[t.Tid] {
				continue
			}
			// The agent a role was tried with is a recorded fact, so the command the
			// plan prints carries it: a step that omitted it would dispatch with the
			// built-in default and quietly disagree with the project's preference.
			out.Steps = append(out.Steps, stepOf(project, dir, byScope[scope], t, byTid, ix, now, launches, live, blind))
		}
	}
	return out, nil
}

// PlanReport is the answer: one step per open task in view.
type PlanReport struct {
	Steps []PlanStep `json:"steps"`
	// Warning says why the pane question could not be answered. The plan still
	// answers from rows: what a launcher cannot confirm is reported, and the states
	// that depend on it wait rather than guess.
	Warning string `json:"warning,omitempty"`
}

// PlanStep is one task and the one thing that advances it.
//
// A step carrying a Command is the caller's next action; a step without one is a
// reason to leave the task alone. `State` names which, so a caller reads a word
// instead of inferring from an empty field.
type PlanStep struct {
	Project string `json:"project"`
	Task    string `json:"task"`
	Kind    string `json:"kind"`
	State   string `json:"state"`
	Reason  string `json:"reason"`
	Command string `json:"command,omitempty"`
	// Session is the identity the command must be run as, when the rows name one.
	Session string `json:"session,omitempty"`
}

// The plan states. A state with a command says what to run; a state without one
// says why there is nothing to run.
const (
	PlanUnowned      = "unowned"         // nothing holds it and no agent is alive: dispatch a worker
	PlanWorking      = "working"         // a pane fs started is alive: its turn
	PlanHeld         = "held"            // a live claim and no pane of fs's making: wait
	PlanAwaitingRev  = "awaiting-review" // the work is reported done and no review task exists
	PlanReviewOpen   = "review-open"     // a review task exists and has not answered this round
	PlanReviewReady  = "review-ready"    // a review can be dispatched: its tree is recorded
	PlanReadyToClose = "ready-to-close"  // the three answers are recorded: the gate decides
	PlanGateRefused  = "gate-refused"    // the gate declined to close and named what is missing
	PlanNeedsFix     = "needs-fix"       // a negative verdict after the newest dev-done
	PlanBlockedTree  = "blocked-on-tree" // a review whose development task has not named a tree
	PlanBlind        = "launcher-blind"  // a pane fs cannot see: the question has no answer
	PlanNeedsPath    = "needs-path"      // a dispatch with no working directory: the path is the missing fact
	PlanUnnamed      = "unnamed"         // no branch names this combination: reported, not guessed
)

// planScope answers which scopes are in view and, when a binding narrows it to
// one task, which task: a bound session sees its own task and nothing else, an
// unbound session may see the project it names, and the user sees every project.
func planScope(rows []memory.Row, ix *memory.Index, in StatusInput) (map[string]bool, map[string]bool, error) {
	scopes := map[string]bool{}
	// The directory is the weakest of the three facts, so it decides only when no
	// flag does: a project named on the command line and a session's own binding
	// both outrank where the reader happens to stand.
	project := in.Project
	if project == "" && !in.All {
		project = projectAt(rows, in.Cwd)
	}
	switch {
	case in.Session != "":
		bound, isBound := ix.Binding(in.Session)
		if isBound {
			scope := scopeOf(rows, in.Session)
			if scope == "" {
				return nil, nil, fmt.Errorf("session %s is bound to task %s, which has no row in view", in.Session, bound)
			}
			if in.Project != "" && memory.Scope(in.Project) != scope {
				return nil, nil, fmt.Errorf("session %s is bound in %s, not %s: an agent reads only the project its binding names",
					in.Session, projectOf(rows, in.Session), in.Project)
			}
			scopes[scope] = true
			return scopes, map[string]bool{bound: true}, nil
		}
		if project == "" {
			return nil, nil, fmt.Errorf("session %s holds no task: name --project to see what is available", in.Session)
		}
		scopes[memory.Scope(project)] = true
	case project != "":
		scopes[memory.Scope(project)] = true
	default:
		for _, r := range rows {
			scopes[r.Scope] = true
		}
	}
	return scopes, nil, nil
}

// projectAt names the project whose newest recorded directory contains dir, or ""
// when no project claims it. The longest match wins: a project can sit inside
// another project's tree, and the inner binding is the one that named this
// directory. A match has to end at a path separator, so /x/y never answers for
// /x/yz — a prefix that is not a directory is not a parent.
func projectAt(rows []memory.Row, dir string) string {
	dir = filepath.Clean(strings.TrimSpace(dir))
	if !filepath.IsAbs(dir) {
		return ""
	}
	byScope := map[string][]memory.Row{}
	for _, r := range rows {
		byScope[r.Scope] = append(byScope[r.Scope], r)
	}
	best, bestLen := "", 0
	for scope, of := range byScope {
		project, ok := memory.Project(scope)
		if !ok {
			continue
		}
		base := projectDir(of)
		if base == "" || !within(dir, base) || len(base) <= bestLen {
			continue
		}
		best, bestLen = project, len(base)
	}
	return best
}

// within reports whether dir is base or sits under it.
func within(dir, base string) bool {
	return dir == base || strings.HasPrefix(dir, strings.TrimSuffix(base, "/")+"/")
}

// stepOf is the precedence: first match wins, and every branch returns.
func stepOf(project, dir string, rows []memory.Row, t Task, byTid map[string]Task, ix *memory.Index, now time.Time,
	launches map[string]launchExtra, live map[string]string, blind string) PlanStep {
	step := PlanStep{Project: project, Task: t.Tid, Kind: t.Kind}
	events := eventsFor(ix, t.Tid, now)
	claim, held := ix.Claim(t.Tid)
	liveClaim := held && claim.Live(now)
	// The agent a role is tried with is a recorded fact, and a kind that already
	// failed in this attempt is not a candidate: the command the plan prints carries
	// the kind it means, so a reader never dispatches on a default the rows overruled.
	kind, _, exhausted := pickKind(rows, events, t, claim, held, "")
	step.Session = claim.Session
	_, launched := launches[t.Tid]
	alive := paneAlive(launches, live, t.Tid)

	if t.ParentDev == "" {
		return devStep(step, dir, kind, exhausted, t, byTid, ix, now, events, claim, liveClaim, launched, alive, blind)
	}
	return reviewStep(step, kind, exhausted, t, byTid, ix, now, events, claim, liveClaim, launched, alive, blind)
}

// kindFlag is the agent a preference names, as a flag, or nothing when the project
// recorded none and the built-in default stands.
func kindFlag(kind string) string {
	if kind == "" {
		return ""
	}
	return " --kind " + kind
}

// paneAlive says whether the launcher lists the pane fs recorded for a task. It is
// false when fs launched nothing for it, which is a different fact from a gone
// pane and is why the callers check the launch row separately.
func paneAlive(launches map[string]launchExtra, live map[string]string, tid string) bool {
	ex, launched := launches[tid]
	if !launched || ex.Pane == "" {
		return false
	}
	status, ok := live[ex.Pane]
	return ok && status != StatusGone
}

// devStep answers the development task: reported done, then alive, then held, then
// unowned.
func devStep(step PlanStep, dir, kind string, exhausted bool, t Task, byTid map[string]Task, ix *memory.Index, now time.Time,
	events []Evidence, claim memory.Claim, liveClaim, launched, alive bool, blind string) PlanStep {
	// Reported done is read first: the developer's next act — adding the review —
	// is owed whether or not its pane is still drawing.
	if at := doneAt(events); !at.IsZero() {
		reviews := reviewsOf(t.Tid, byTid)
		if len(reviews) == 0 {
			step.State = PlanAwaitingRev
			step.Reason = "the work is reported done and no review task exists: the round cannot advance without one"
			step.Command = fmt.Sprintf("fs add --project %s --goal 'review %s' --review-of %s", step.Project, t.Tid, t.Tid)
			return step
		}
		if word, ok := negativeAfter(reviews, ix, now, at); ok {
			step.State = PlanNeedsFix
			step.Reason = fmt.Sprintf("the review answered %s after the newest dev-done: the developer owes a fix and a new dev-done at a new commit", word)
			return step
		}
		step.State = PlanReviewOpen
		step.Reason = "the review task exists and has not answered this round"
		return step
	}
	if alive && blind == "" {
		step.State = PlanWorking
		step.Reason = "the agent fs started for this task is alive; its turn"
		return step
	}
	if liveClaim {
		step.State = PlanHeld
		step.Reason = fmt.Sprintf("held by session %s until %s, and fs launched no pane for it: whoever holds it works it",
			claim.Session, claim.Expires().UTC().Format(time.RFC3339))
		return step
	}
	if blind != "" && launched {
		step.State = PlanBlind
		step.Reason = blind + ": fs cannot tell whether its pane for this task is still running, so it will not start a second one"
		return step
	}
	where, why := planDir(step.Project, dir, t)
	if why != "" {
		step.State = PlanNeedsPath
		step.Reason = why
		return step
	}
	if exhausted {
		step.State = PlanKindFailed
		step.Reason = "every agent kind this project lists for the work failed to start: fix the launcher, or record another list with fs pref"
		return step
	}
	step.State = PlanUnowned
	step.Reason = "nothing holds it, no agent fs started is alive, and no work is reported: the round needs a worker"
	step.Command = fmt.Sprintf("fs dispatch --project %s --task %s --dir %s%s", step.Project, t.Tid, where, kindFlag(kind))
	return step
}

// reviewStep answers the review task: its tree, then its answers, then the close,
// then whether anyone is working it.
func reviewStep(step PlanStep, kind string, exhausted bool, t Task, byTid map[string]Task, ix *memory.Index, now time.Time,
	events []Evidence, claim memory.Claim, liveClaim, launched, alive bool, blind string) PlanStep {
	dev, ok := byTid[t.ParentDev]
	if !ok {
		step.State = PlanUnnamed
		step.Reason = fmt.Sprintf("its development task %s has no row in view", t.ParentDev)
		return step
	}
	devEvents := eventsFor(ix, dev.Tid, now)
	tree := newestDevDoneDigest(devEvents)
	treeAt := doneAt(devEvents)
	if tree == "" {
		step.State = PlanBlockedTree
		step.Reason = fmt.Sprintf("%s has not reported dev-done with a digest: there is no tree to review yet", dev.Tid)
		return step
	}
	// An answered round belongs to the gate, and the gate is the only arbiter of
	// whether it will pass: the plan points at it rather than repeating its
	// arithmetic, so the two cannot disagree.
	if passed, missing, failed := slotsAt(events, claim.Session, tree, t); len(passed) == len(reviewSlots) && len(missing) == 0 && len(failed) == 0 {
		step.State = PlanReadyToClose
		step.Reason = fmt.Sprintf("all three questions are answered at %s: the completion gate decides the close", tree)
		step.Command = fmt.Sprintf("fs done --project %s --session %s --task %s", step.Project, claim.Session, t.Tid)
		return step
	}
	// A refusal or a verdict answers one tree. A newer dev-done is a newer tree, so
	// the older word is history: it says what happened to code that has been
	// replaced, and reading it as current would leave the round with two steps that
	// both wait — the developer's step waiting on the review, the review's step
	// waiting on a fix that has already been made.
	if ev, ok := newestRefusal(events); ok && answersCurrentTree(ev, treeAt) {
		step.State = PlanGateRefused
		step.Reason = "the gate declined to close: " + ev.Note
		return step
	}
	if ev, ok := newestNegative(events); ok && answersCurrentTree(ev, treeAt) {
		step.State = PlanNeedsFix
		step.Reason = fmt.Sprintf("this round ended in %s%s: the developer owes a fix, and this review is reopened with it",
			ev.State, question(ev))
		return step
	}
	if alive && blind == "" {
		step.State = PlanWorking
		step.Reason = "the reviewer fs started is alive; its turn"
		return step
	}
	if liveClaim {
		step.State = PlanHeld
		step.Reason = fmt.Sprintf("held by session %s until %s, and fs launched no pane for it: whoever holds it works it",
			claim.Session, claim.Expires().UTC().Format(time.RFC3339))
		return step
	}
	if blind != "" && launched {
		step.State = PlanBlind
		step.Reason = blind + ": fs cannot tell whether its pane for this review is still running"
		return step
	}
	if exhausted {
		step.State = PlanKindFailed
		step.Reason = "every agent kind this project lists for review work failed to start: fix the launcher, or record another list with fs pref"
		return step
	}
	step.State = PlanReviewReady
	step.Reason = fmt.Sprintf("%s reports a tree at %s and no reviewer is working it", dev.Tid, tree)
	step.Command = fmt.Sprintf("fs dispatch --project %s --task %s --worktree%s", step.Project, t.Tid, kindFlag(kind))
	return step
}

// planDir names where a dispatch would run, in the order fs resolves one — the
// project's binding, then the task's own — but without choosing for the caller: a
// missing or dead directory is a fact to report, not a command to print that the
// launcher would refuse a moment later.
func planDir(project, projectDir string, t Task) (string, string) {
	dir := projectDir
	if dir == "" {
		dir = t.ProjectPath
	}
	if dir == "" {
		return "", "no recorded path: a dispatch would have no working directory — record one with fs path --project " + project + " --path <the checkout>, then ask again"
	}
	abs, err := cleanPath(dir)
	if err != nil {
		return "", "the recorded path " + dir + " cannot be read: " + err.Error()
	}
	if info, err := os.Stat(abs); err != nil || !info.IsDir() {
		return "", "the recorded path " + abs + " is not an existing directory: record where the work runs with fs path --project " + project + " --path <the checkout>"
	}
	return abs, ""
}

// reviewsOf is the review tasks of one development task, in order. One review per
// development task for its life, so this is a list only because the rows are.
func reviewsOf(tid string, byTid map[string]Task) []Task {
	var out []Task
	for _, t := range byTid {
		if t.ParentDev == tid {
			out = append(out, t)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Tid < out[j].Tid })
	return out
}

// negativeAfter reports the word of a review that answered negatively no earlier
// than the report it answers.
func negativeAfter(reviews []Task, ix *memory.Index, now time.Time, reported time.Time) (string, bool) {
	for _, r := range reviews {
		ev, ok := newestNegative(eventsFor(ix, r.Tid, now))
		if !ok {
			continue
		}
		if ev.At == nil || !ev.At.Before(reported) {
			return ev.State + question(ev), true
		}
	}
	return "", false
}

// answersCurrentTree says whether a word was written about the tree that stands
// now. A word with no time answers for itself: fs writes one only from rows that
// carry a date, so an undated one is from before the record kept times.
func answersCurrentTree(ev Evidence, treeAt time.Time) bool {
	if ev.At == nil || treeAt.IsZero() {
		return true
	}
	return !ev.At.Before(treeAt)
}

// newestNegative is the newest word that ended a round for the worse: a verdict,
// or one review question answered fail or blocked. The question counts because the
// close refuses until every one of the three passes, so a failed answer ends the
// round as surely as a verdict does — and a plan that read only verdicts would leave
// the developer waiting on a review that has already answered.
func newestNegative(events []Evidence) (Evidence, bool) {
	for _, ev := range events {
		if ev.Role != "review" || !negativeState(ev.State) {
			continue
		}
		return ev, true
	}
	return Evidence{}, false
}

// question names the review question a word answered, when it answered one.
func question(ev Evidence) string {
	if ev.Slot == "" {
		return ""
	}
	return " on the " + ev.Slot + " question"
}

// newestRefusal is the newest completion refusal, which is not a verdict: the gate
// declining to close says nothing about the work.
func newestRefusal(events []Evidence) (Evidence, bool) {
	for _, ev := range events {
		if ev.Role == "review" && ev.State == "refused" {
			return ev, true
		}
	}
	return Evidence{}, false
}

func negativeState(state string) bool {
	return state == "fail" || state == "blocked"
}
