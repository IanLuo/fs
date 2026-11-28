package coord

import (
	"fmt"
	"sort"
	"time"

	"github.com/flagship-dev/flagship/internal/memory"
)

// maxEvidence bounds the reports a status listing carries per task. Status is a
// summary; the full set stays in memstore for a reader that asks for it.
const maxEvidence = 20

// StatusInput is one status question: a project's work, an agent's own task, or
// everything fs is coordinating.
type StatusInput struct {
	Project string
	Session string
	// Launcher asks whether the agents fs started still exist. Nil means no
	// process view: every task's process then reads unknown, which is the truth —
	// fs knows what it launched, not what is running.
	Launcher Launcher

	// Plan only. Cwd is where the reader stands: a directory inside a project
	// names that project, so the plan answers for the work in front of the
	// agent instead of for the whole board. All skips that: the board, on
	// request, from anywhere.
	Cwd string
	All bool
}

// Process is what the launcher says about the agent fs started for a task.
//
// It is a second, orthogonal fact beside the lease. A lease says whether a session
// is *writing*; a process says whether it merely exists. A lapsed lease reads
// unknown, never dead, and only the launcher can tell a slow agent from a gone one.
// `Status` is one of working, idle, gone, or unknown — unknown when fs has no
// launch record for the task (a pane somebody else opened) or no launcher to ask.
type Process struct {
	Status string     `json:"status"`
	Pane   string     `json:"pane,omitempty"`
	Name   string     `json:"name,omitempty"`
	At     *time.Time `json:"launched,omitempty"`
	// CallerPane is the pane that asked for this launch, when fs recorded one.
	// It is read from the newest launch row, so a re-dispatch reports the newest
	// caller; a task with no launch record carries no caller.
	CallerPane string `json:"caller_pane,omitempty"`
}

// Process statuses, plus the one fs reports when it cannot answer.
const (
	ProcessWorking = "working"
	ProcessIdle    = "idle"
	ProcessGone    = "gone"
	ProcessUnknown = "unknown"
)

// Observed is one status as its source reported it, with how stale it is.
//
// Two fields carry two different facts, and keeping them apart is the point.
// `state` is the verdict: a stale observation reads as unknown, because expiry
// never means live, idle or done — an agent that stopped writing is an agent whose
// state nobody knows, and saying otherwise invents a fact the evidence does not
// carry. `reported` is the fact the verdict was computed from: what that source
// last said, however long ago, with `age_seconds` beside it. Dropping it would
// erase the difference between an agent that finished and one that vanished.
type Observed struct {
	State    string     `json:"state"`
	Reported string     `json:"reported,omitempty"`
	Session  string     `json:"session,omitempty"`
	Role     string     `json:"role,omitempty"`
	Source   string     `json:"source"`
	At       *time.Time `json:"at,omitempty"`
	Age      *float64   `json:"age_seconds,omitempty"`
	Fresh    bool       `json:"fresh"`
}

// The two positions a round can wait in. They are derived from rows, never
// written: `awaiting-review` is development work reported done with no review task
// to take it, and `review-open` is a review that has not answered the round the
// developer is in — no verdict, or a verdict older than the newest dev-done.
const (
	RoundAwaitingReview = "awaiting-review"
	RoundReviewOpen     = "review-open"
)

// TaskStatus is one task with everything a reader needs to act on it.
type TaskStatus struct {
	Task  string `json:"task"`
	Kind  string `json:"kind"`
	State string `json:"state"`
	// RoundState is where the round waits, derived on every read: awaiting-review
	// once the development work is reported done and no review task exists,
	// review-open while the newest review of that work carries no answer newer than
	// the dev-done. Empty once an answer is written — a pass hands the round to the
	// gate, a negative verdict ends it — and empty before the work is reported. It
	// is a new field rather than a new `state`
	// value because `state` is the word callers act on: a task a caller sees as
	// `open` must stay actable.
	RoundState   string     `json:"round_state,omitempty"`
	Goal         string     `json:"goal"`
	Checks       []string   `json:"checks"`
	ProjectPath  string     `json:"project_path,omitempty"`
	ParentDev    string     `json:"parent_dev,omitempty"`
	Session      string     `json:"session,omitempty"`
	Round        int        `json:"round,omitempty"`
	LeaseExpires *time.Time `json:"lease_expires,omitempty"`
	LeaseLive    bool       `json:"lease_live"`
	Process      Process    `json:"process"`
	Agent        Observed   `json:"agent"`
	Runtime      Observed   `json:"runtime"`
	Evidence     []Evidence `json:"evidence,omitempty"`
}

// ProjectStatus is one project's tasks, and where its work runs.
type ProjectStatus struct {
	Project string `json:"project"`
	// Dir is the directory a dispatch for this project would start in: its newest
	// `fs path` binding, or empty when the project never recorded one and each task
	// falls back to its own path. It is read from the rows on every call, so a
	// binding is never a cached answer a reader could see out of date.
	Dir   string       `json:"dir,omitempty"`
	Tasks []TaskStatus `json:"tasks"`
}

// StatusReport is the answer to a status question: one entry per project in view.
type StatusReport struct {
	Projects []ProjectStatus `json:"projects"`
	// ProcessWarning says why the process view is unavailable, when it is. A
	// status read still answers: the rows are the evidence, the launcher is a
	// convenience, and an absent launcher must not make a read fail.
	ProcessWarning string `json:"process_warning,omitempty"`
}

// Status derives what fs knows from rows alone. Nothing here is cached and
// nothing is persisted: a longer history costs read latency, not a store to
// repair.
//
// Every read is one fs-scoped listing plus an in-process filter. A session's view
// is limited to what its binding authorizes; the aggregate view across projects
// is the user's.
func Status(s *memory.Store, in StatusInput) (StatusReport, error) {
	if in.Session != "" {
		if err := memory.ValidID("session", in.Session); err != nil {
			return StatusReport{}, err
		}
	}
	if in.Project != "" {
		if err := memory.ValidProject(in.Project); err != nil {
			return StatusReport{}, err
		}
	}
	rows, err := s.AllRows()
	if err != nil {
		return StatusReport{}, err
	}
	ix := memory.NewIndex(rows)
	now := s.Now()

	// A session's authority comes from its binding, and the binding is a row in
	// exactly one scope. Locate it first: a bound session reads one task, an
	// unbound one may read the project it names and nothing more.
	scopes := map[string]bool{}
	var onlyTask string
	if in.Session != "" {
		bound, isBound := ix.Binding(in.Session)
		if isBound {
			if in.Project != "" && memory.Scope(in.Project) != scopeOf(rows, in.Session) {
				return StatusReport{}, fmt.Errorf("session %s is bound in %s, not %s: an agent reads only the project its binding names",
					in.Session, projectOf(rows, in.Session), in.Project)
			}
			scope := scopeOf(rows, in.Session)
			if scope == "" {
				return StatusReport{}, fmt.Errorf("session %s is bound to task %s, which has no row in view", in.Session, bound)
			}
			scopes[scope] = true
			onlyTask = bound
		} else {
			// Unbound: no authority beyond discovery of the named project, and no
			// aggregate view at all.
			if in.Project == "" {
				return StatusReport{}, fmt.Errorf("session %s holds no task: name --project to see what is available", in.Session)
			}
			scopes[memory.Scope(in.Project)] = true
		}
	} else if in.Project != "" {
		scopes[memory.Scope(in.Project)] = true
	} else {
		for _, r := range rows {
			scopes[r.Scope] = true
		}
	}

	byScope := map[string][]memory.Row{}
	for _, r := range rows {
		if !scopes[r.Scope] {
			continue
		}
		byScope[r.Scope] = append(byScope[r.Scope], r)
	}

	// One launcher read for the whole listing. A failure is not a refusal: reading
	// never fails closed, so the report says the process view is unavailable and
	// carries on with what the rows say.
	var live map[string]string
	var warn string
	if in.Launcher != nil {
		if live, err = in.Launcher.List(); err != nil {
			live, warn = nil, "cannot see running agents: "+err.Error()
		}
	}
	launches := newestLaunches(rows)

	out := StatusReport{Projects: []ProjectStatus{}}
	for _, scope := range sortedKeys(scopes) {
		project, ok := memory.Project(scope)
		if !ok {
			continue
		}
		entry := ProjectStatus{Project: project, Dir: projectDir(byScope[scope]), Tasks: []TaskStatus{}}
		tasks := allTasks(byScope[scope])
		rounds := roundStates(tasks, ix, now)
		for _, task := range tasks {
			if onlyTask != "" && task.Tid != onlyTask {
				continue
			}
			entry.Tasks = append(entry.Tasks, statusOf(task, ix, now, launches, live, in.Launcher != nil && warn == "", rounds[task.Tid]))
		}
		out.Projects = append(out.Projects, entry)
	}
	out.ProcessWarning = warn
	return out, nil
}

// newestLaunches indexes the newest launch record per task, so a task launched
// twice is described by the agent that is running now.
func newestLaunches(rows []memory.Row) map[string]launchExtra {
	out := map[string]launchExtra{}
	for _, r := range rows {
		ex, ok := decodeLaunch(r)
		if !ok {
			continue
		}
		if prev, ok := out[ex.Task]; !ok || ex.At.After(prev.At) {
			out[ex.Task] = ex
		}
	}
	return out
}

// processOf says what is running for a task. A task fs never launched reads
// unknown, never gone: fs closes what it opened, and a pane somebody started by
// hand is not fs's to judge — nor is a live agent that has simply stopped writing.
func processOf(task string, launches map[string]launchExtra, live map[string]string, canSee bool) Process {
	ex, ok := launches[task]
	if !ok {
		return Process{Status: ProcessUnknown}
	}
	at := ex.At.UTC()
	p := Process{Pane: ex.Pane, Name: ex.Name, At: &at, CallerPane: ex.CallerPane, Status: ProcessUnknown}
	if !canSee {
		return p
	}
	if status, alive := live[ex.Pane]; alive {
		if status == StatusWorking {
			p.Status = ProcessWorking
		} else {
			p.Status = ProcessIdle
		}
		return p
	}
	p.Status = ProcessGone
	return p
}

// statusOf derives one task's state, who holds it, what was reported about it and
// how stale each of those facts is.
func statusOf(task Task, ix *memory.Index, now time.Time, launches map[string]launchExtra, live map[string]string, canSee bool, round string) TaskStatus {
	st := TaskStatus{
		Task:        task.Tid,
		Kind:        task.Kind,
		Goal:        task.Goal,
		Checks:      task.Checks,
		ProjectPath: task.ProjectPath,
		ParentDev:   task.ParentDev,
		State:       "open",
		RoundState:  round,
		Process:     processOf(task.Tid, launches, live, canSee),
	}
	if task.done {
		st.State = "done"
	}
	// Who holds it, and is that holder still writing?
	if held, ok := ix.Claim(task.Tid); ok {
		expires := held.Expires().UTC()
		st.Session, st.Round, st.LeaseExpires = held.Session, held.Round, &expires
		st.LeaseLive = held.Live(now)
		// An expired lease frees the task for a new session; it never marks work
		// complete, so a lapsed claim reads as open, not as done.
		if !task.done && st.LeaseLive {
			st.State = "claimed"
		}
	}

	events := eventsFor(ix, task.Tid, now)
	st.Agent = observed(events, "dev", "review")
	st.Runtime = observed(events, "runtime")
	// Every report the task carries, whatever role wrote it. A development report
	// is what says where the work stopped — the note and digest are the only
	// record a resuming session has of the reasoning that did not survive — and a
	// review's is the run that closed it, or the reason it stayed open. Newest
	// first, bounded by eventsFor: status carries reports, never a transcript.
	st.Evidence = events
	return st
}

// roundStates derives where each open task's round stands, from rows alone. The
// dev-done refusal is what stops a round from stalling without a review task;
// this is what makes such a round visible when it exists anyway — a row written
// before that refusal, which append-only records cannot rewrite.
func roundStates(tasks []Task, ix *memory.Index, now time.Time) map[string]string {
	// Where a round stands is a comparison of two writes, not the existence of one:
	// a verdict recorded before the developer reported again is history for the
	// round the developer is in, so both sides are dated and the newer decides.
	devDone := map[string]time.Time{} // development task → its newest dev-done
	verdict := map[string]time.Time{} // review task → its newest decisive verdict
	reviews := map[string][]string{}  // development task → its review tasks
	for _, t := range tasks {
		if t.done {
			continue
		}
		if t.ParentDev != "" {
			reviews[t.ParentDev] = append(reviews[t.ParentDev], t.Tid)
			verdict[t.Tid] = reviewedAt(eventsFor(ix, t.Tid, now))
			continue
		}
		if at := doneAt(eventsFor(ix, t.Tid, now)); !at.IsZero() {
			devDone[t.Tid] = at
		}
	}
	// A round waits in exactly two places: for a review task to exist, and for its
	// review to answer. Once an answer is written — pass or fail — nothing stands
	// between steps, so nothing is named: on pass the gate is next, and a negative
	// verdict ends the round and leaves the developer owing a fix.
	out := map[string]string{}
	for _, t := range tasks {
		if t.done {
			continue
		}
		if t.ParentDev != "" {
			if waitsOnReview(devDone[t.ParentDev], verdict[t.Tid]) {
				out[t.Tid] = RoundReviewOpen
			}
			continue
		}
		reported, ok := devDone[t.Tid]
		if !ok {
			continue
		}
		open := false
		for _, rid := range reviews[t.Tid] {
			if waitsOnReview(reported, verdict[rid]) {
				open = true
			}
		}
		switch {
		case open:
			out[t.Tid] = RoundReviewOpen
		case len(reviews[t.Tid]) == 0:
			out[t.Tid] = RoundAwaitingReview
		}
	}
	return out
}

// waitsOnReview reports whether a round is still waiting on its review, given when
// the development work was last reported finished and when the review last
// answered. An answer recorded no earlier than the report it answers is that
// report's answer, a tie included: two writes cannot be ordered beyond the clock,
// and the verdict that was written decides the round either way.
func waitsOnReview(reported, answered time.Time) bool {
	return answered.IsZero() || answered.Before(reported)
}

// doneAt is when the development task last reported its work finished. It is the
// newest such report whatever its age: where a round stands is a fact about the
// record, not about liveness, so a dev-done written before a lease lapsed still
// dates the step.
func doneAt(events []Evidence) time.Time {
	for _, ev := range events {
		if ev.Role == "dev" && ev.State == "dev-done" && ev.At != nil {
			return *ev.At
		}
	}
	return time.Time{}
}

// reviewedAt is when a review last answered its round. An answer names a slot on a
// report that answers all three, so an event carrying a slot is evidence about a
// check, not the verdict; only the decisive states count.
func reviewedAt(events []Evidence) time.Time {
	for _, ev := range events {
		if ev.Role != "review" || ev.Slot != "" {
			continue
		}
		if ev.State == "pass" || ev.State == "fail" || ev.State == "blocked" {
			if ev.At != nil {
				return *ev.At
			}
		}
	}
	return time.Time{}
}

// observed picks the newest report of one kind and says whether it still stands.
// Nothing observed, or observed too long ago, is unknown — never idle, never
// alive, never done. A close is skipped: it is the round's end, not an observation
// of an agent, and letting it win here would invent a state the vocabulary does not
// have for the callers that read these cells.
func observed(events []Evidence, roles ...string) Observed {
	for _, ev := range events {
		if ev.State == stateClosed {
			continue
		}
		want := false
		for _, role := range roles {
			if ev.Role == role {
				want = true
				break
			}
		}
		if !want {
			continue
		}
		fresh := ev.Age != nil && *ev.Age <= memory.DefaultTTL.Seconds()
		out := Observed{
			State: ev.State, Reported: ev.State, Session: ev.Session, Role: ev.Role,
			Source: "fs.event", At: ev.At, Age: ev.Age, Fresh: fresh,
		}
		if !fresh {
			out.State = "unknown"
		}
		return out
	}
	return Observed{State: "unknown", Source: "none"}
}

// scopeOf returns the scope a session's binding row lives in.
func scopeOf(rows []memory.Row, sid string) string {
	for _, r := range rows {
		if r.Kind != memory.KindBind {
			continue
		}
		if got, _ := memory.ParseSession(r.OriginID); got == sid {
			return r.Scope
		}
	}
	return ""
}

// projectOf names the project a session is bound in, for a refusal's wording.
func projectOf(rows []memory.Row, sid string) string {
	project, ok := memory.Project(scopeOf(rows, sid))
	if !ok {
		return "no project"
	}
	return project
}

// sortedKeys orders scopes so two runs of the same query read the same way.
func sortedKeys(set map[string]bool) []string {
	out := make([]string, 0, len(set))
	for k := range set {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
