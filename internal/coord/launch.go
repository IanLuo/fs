package coord

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/flagship-dev/flagship/internal/memory"
)

// Launcher is the whole of what fs knows about processes: start an agent, ask
// which agents exist, close one. fs configures one launcher and there is no
// fallback. A launcher that cannot start is a misconfiguration and a refusal —
// never a retry, because a broken launcher retried is a room full of agents
// burning tokens.
//
// List returns every live agent by pane, in one call. One call matters because a
// status listing and a reap pass each ask about every agent they know: a claim
// lease says whether an agent is *writing*, and silence is not death, so the only
// way to tell a dead agent from a slow one is to ask the launcher — once per
// listing, not once per row.
type Launcher interface {
	// Start makes the pane and starts the agent in it, and stops there: fs records
	// the launch before the agent is told what to do, so the record exists before
	// the work the record describes. A launcher that delivered the prompt here
	// would return only once the agent had finished its turn, and a round that
	// ends inside that turn closes before its own launch row is written.
	Start(LaunchSpec) (Handle, error)
	// Prompt hands the agent its work. Its failure is not a verdict: an agent that
	// never reads the prompt never claims, and the round's lease decides what
	// happens next.
	Prompt(Handle, string) error
	List() (map[string]string, error)
	Close(Handle) error
}

// LaunchSpec is one agent to start: who it claims as and where it works.
type LaunchSpec struct {
	Name string
	Kind string
	Dir  string
	// Session is the identity fs minted for this attempt. A launcher that can put
	// it in the pane's environment does; the prompt always names it, so an agent
	// started by a launcher that cannot still asks for its own plan.
	Session string
}

// Handle is what a launcher returns and what a later Status or Close needs.
type Handle struct {
	Pane string `json:"pane,omitempty"`
	Name string `json:"name,omitempty"`
	Dir  string `json:"dir,omitempty"`
}

// Agent statuses a launcher may report.
const (
	StatusWorking = "working"
	StatusIdle    = "idle"
	StatusGone    = "gone"
)

// dispatchPoll is how often the waiting dispatcher re-reads the store. The
// signals are rows another process writes, so only a fresh listing can see them.
const dispatchPoll = 250 * time.Millisecond

// DispatchInput is one request to start an agent for a task.
type DispatchInput struct {
	Project string
	Task    string
	Kind    string // default pi
	Dir     string // default: --dir, then the newest fs path binding, then the task's path

	// Wait is the window in which the agent must claim the task or write
	// evidence. Zero — the default — returns as soon as the launch is recorded,
	// which is all the spec asks of dispatch: a pane that exists is not evidence
	// that the agent took the prompt, and asking later is what status is for.
	Wait time.Duration

	// Worktree asks fs to make the review's own checkout: the developer's newest
	// dev-done digest, checked out in a sibling directory, so the reviewer starts
	// independent by construction instead of by instruction. It is a refusal on
	// anything but a review task.
	Worktree bool

	// Caller is the pane that asked for the work, when one was named. It is
	// carried, never guessed: empty means the caller is unknown, not that the
	// dispatcher is the caller. cap addresses the round's end to this pane.
	Caller string
}

// PriorLaunch names an earlier launch of the same task. It is set when a
// re-dispatch is allowed because that attempt was never seen to start.
type PriorLaunch struct {
	Session string `json:"session"`
	Pane    string `json:"pane,omitempty"`
	At      string `json:"at,omitempty"`
}

// DispatchResult is what was started, and as whom.
type DispatchResult struct {
	Task    string `json:"task"`
	Kind    string `json:"kind"`
	Session string `json:"session"`
	Pane    string `json:"pane,omitempty"`
	Name    string `json:"name,omitempty"`
	Dir     string `json:"dir"`
	Prompt  string `json:"prompt"`
	// CallerPane is who asked for this launch, when it was known. A finished
	// round can then be addressed to the pane that is waiting for it.
	CallerPane string       `json:"caller_pane,omitempty"`
	Previous   *PriorLaunch `json:"previous,omitempty"`
}

// Dispatch starts one agent for one task. fs chooses the session id, records the
// launch, hands the agent its work, and — only if asked — waits to see it take the
// task.
//
// The order matters more than anything else here:
//
//  1. Read only: does the task exist, is it closed, does it have a live holder, is
//     the agent already launched for it still running, is there a directory to
//     work in? All refusals happen here, before anything is started, so a typo
//     cannot leave an orphan pane behind.
//  2. Start the agent, and stop: a pane with an agent in it and nothing asked of
//     it yet. A failure here is reported and not retried.
//  3. Record `launch:<tid>:<sid>`: the kind, the pane, the directory, the time and
//     the session id. Before the prompt, because delivering the prompt returns
//     only when the agent's turn ends, and a round can close inside that turn —
//     it would then close before the launch it needs to clean up existed.
//  4. Hand over the prompt. A refusal from the launcher is a hint, not a verdict.
//  5. If a window was asked for, watch for one of two signals from that session:
//     the task claimed by it, or any evidence from it. A pane that exists is not
//     evidence that the agent took the prompt. Expiry leaves the pane open — a slow
//     start must not be killed — and is a refusal naming the pane and the session.
//
// The agent claims itself, under the id in the prompt, so the bind is still the
// agent's own write: fs starts the process, it does not claim on the agent's
// behalf. An agent that never claims leaves a launch record and no claim, which is
// exactly what `reap` needs to find it — and what makes a re-dispatch safe.
func Dispatch(s *memory.Store, in DispatchInput, l Launcher) (DispatchResult, error) {
	if err := memory.ValidProject(in.Project); err != nil {
		return DispatchResult{}, err
	}
	if err := memory.ValidID("task", in.Task); err != nil {
		return DispatchResult{}, err
	}
	scope := memory.Scope(in.Project)
	rows, err := s.Rows(scope)
	if err != nil {
		return DispatchResult{}, err
	}

	task, err := loadTask(rows, in.Task)
	if err != nil {
		return DispatchResult{}, err
	}
	if in.Kind == "" {
		// The project's note names the kinds its roles are tried with, and nothing
		// else may: a kind the caller did not name and the project did not write
		// would be fs choosing an agent on nobody's behalf.
		if ladder := agentLadder(rows, task.Kind); len(ladder) > 0 {
			in.Kind = ladder[0]
		} else {
			in.Kind = "pi"
		}
	}
	if err := memory.ValidID("kind", in.Kind); err != nil {
		return DispatchResult{}, err
	}
	if task.done {
		return DispatchResult{}, fmt.Errorf("%s is closed; a completed task is never reopened, so there is nothing to start", task.Tid)
	}
	now := s.Now()
	ix := memory.NewIndex(rows)
	if held, ok := ix.Claim(task.Tid); ok && held.Live(now) {
		return DispatchResult{}, fmt.Errorf("task %s is held by session %s until %s: it is already being worked on",
			task.Tid, held.Session, held.Expires().UTC().Format(time.RFC3339))
	}
	var previous *PriorLaunch
	if prev, ok := latestLaunch(rows, task.Tid); ok {
		// A row and a clock cannot tell a dead agent from a slow one: a lapsed lease
		// means the session stopped writing, and silence is not death. The launcher
		// is the one party that can answer, and it answers the same question for
		// every earlier launch: is that pane still there? Gone is the recovery the
		// no-retry rule leaves open — the rule is about a launcher that fails, not
		// an agent that never woke — and the replacement names the attempt it ends.
		live, err := l.List()
		if err != nil {
			return DispatchResult{}, fmt.Errorf("cannot see the agents already running (%w); refusing to start a second one for %s", err, task.Tid)
		}
		if status, alive := live[prev.Pane]; alive {
			return DispatchResult{}, fmt.Errorf("task %s is already being worked on by session %s (agent %s, pane %s, %s); it is alive even if its lease lapsed — run fs reap or wait for it to finish",
				task.Tid, prev.Session, prev.Name, prev.Pane, status)
		}
		previous = &PriorLaunch{
			Session: prev.Session, Pane: prev.Pane,
			At: prev.At.UTC().Format(time.RFC3339),
		}
	}
	var dir, repo string
	created := false
	if in.Worktree {
		dir, repo, err = mintReviewWorktree(rows, ix, now, task, l, in.Dir)
		if err != nil {
			return DispatchResult{}, err
		}
		created = true
	} else {
		dir, err = resolveDir(in.Dir, rows, task, in.Project)
		if err != nil {
			return DispatchResult{}, err
		}
		if err := refuseReviewInDevCheckout(rows, task, dir); err != nil {
			return DispatchResult{}, err
		}
	}

	sid := dispatchSession(task.Tid, now)
	name := dispatchName(task.Tid, now)
	prompt := dispatchPrompt(task, in.Project, sid, dir, s.Path(), reviewInputOf(rows, ix, now, task))

	handle, err := l.Start(LaunchSpec{Name: name, Kind: in.Kind, Dir: dir, Session: sid})
	if err != nil {
		if created {
			// Nothing ever ran in the directory fs just made, and a refusal must not
			// leave the litter this round exists to remove.
			_ = removeWorktree(repo, dir)
		}
		return DispatchResult{}, fmt.Errorf("launcher refused to start %s: %w", task.Tid, err)
	}

	extra, err := json.Marshal(launchExtra{
		Task: task.Tid, Session: sid, Kind: in.Kind, Role: task.Kind,
		Pane: handle.Pane, Name: handle.Name, Dir: dir, At: now.UTC(),
		CallerPane: in.Caller, Worktree: created,
	})
	if err != nil {
		_ = l.Close(handle)
		return DispatchResult{}, err
	}
	// The launch row lands before the agent is told what to do. Written after the
	// prompt it would be written after whatever the agent did with it — and a round
	// can end inside that turn, which leaves the close and the reap looking for a
	// launch that does not exist yet. The row says only that fs started this pane:
	// whether the agent woke is the launcher's answer, asked when it matters, and
	// not a fact this record could hold before the window it would describe.
	if err := s.PutLaunch(scope, task.Tid, sid, fmt.Sprintf("started %s for %s", in.Kind, task.Tid), string(extra)); err != nil {
		// The agent is running and fs cannot say so. Closing it is the honest move:
		// a process fs cannot account for is exactly what reap exists to prevent.
		_ = l.Close(handle)
		return DispatchResult{}, err
	}

	// A prompt the launcher reports as failed is not a verdict, and the pane stays:
	// herdr exits non-zero when an agent has not visibly started in time, which a
	// real agent usually has not. An agent that truly never read it never claims,
	// and the round's lease — not this call — decides what happens to the pane.
	_ = l.Prompt(handle, prompt)

	// A window is a question, and the answer is this dispatch or a refusal. The row
	// written above already holds what fs knows regardless of how it went.
	if window := in.Wait; window > 0 {
		took, err := waitForAgent(s, scope, task.Tid, sid, window)
		switch {
		case err != nil:
			return DispatchResult{}, fmt.Errorf("cannot read the store while waiting for session %s (pane %s): %w", sid, handle.Pane, err)
		case !took:
			return DispatchResult{}, fmt.Errorf("session %s did not take task %s within %s (pane %s); the pane is left open",
				sid, task.Tid, window, handle.Pane)
		}
	}
	return DispatchResult{
		Task: task.Tid, Kind: in.Kind, Session: sid,
		Pane: handle.Pane, Name: handle.Name, Dir: dir, Prompt: prompt,
		CallerPane: in.Caller, Previous: previous,
	}, nil
}

// refuseReviewInDevCheckout asks the gate's question about independence one step
// earlier. A review judges a tree its author did not work in, so it runs in a
// checkout of its own; asking at the signature refuses a reviewer after it has read
// the code and run every check, while asking here refuses a dispatch that was never
// started. A development task's own dispatch is untouched — the question only has an
// answer when the task names the development task it reviews. A development row
// written before paths were recorded names no directory, and nothing is refused on a
// fact that was never recorded.
func refuseReviewInDevCheckout(rows []memory.Row, review Task, dir string) error {
	if review.ParentDev == "" {
		return nil
	}
	dev, err := loadTask(rows, review.ParentDev)
	if err != nil {
		return err
	}
	if dev.ProjectPath == "" || sameDir(dir) != sameDir(dev.ProjectPath) {
		return nil
	}
	return fmt.Errorf("refusing to dispatch review %s into %s: %s was developed in %s, one directory — a review runs in a checkout of its own: `git worktree add <dir> <commit>` at the commit under review, then dispatch again with --dir <dir>",
		review.Tid, dir, dev.Tid, dev.ProjectPath)
}

// waitForAgent waits until sid claims tid or writes evidence on it. It answers
// false when the window closes with neither. An unreadable store is an error: a
// dispatcher that cannot see the signal cannot confirm anything.
func waitForAgent(s *memory.Store, scope, tid, sid string, window time.Duration) (bool, error) {
	deadline := time.Now().Add(window)
	for {
		rows, err := s.Rows(scope)
		if err != nil {
			return false, err
		}
		ix := memory.NewIndex(rows)
		if held, ok := ix.Claim(tid); ok && held.Session == sid {
			return true, nil
		}
		for _, ev := range ix.Events(tid) {
			if esid, ok := memory.ParseSession(ev.OriginID); ok && esid == sid {
				return true, nil
			}
		}
		remaining := time.Until(deadline)
		if remaining <= 0 {
			return false, nil
		}
		if remaining < dispatchPoll {
			time.Sleep(remaining)
		} else {
			time.Sleep(dispatchPoll)
		}
	}
}

// latestLaunch returns the newest launch record for a task. What that record means
// is decided against the launcher, never against the clock: the record says which
// agent fs started, and only the launcher says whether it still exists.
func latestLaunch(rows []memory.Row, tid string) (launchExtra, bool) {
	var best launchExtra
	var bestAt time.Time
	for _, r := range rows {
		ex, ok := decodeLaunch(r)
		if !ok || ex.Task != tid {
			continue
		}
		if ex.At.After(bestAt) {
			bestAt, best = ex.At, ex
		}
	}
	if best.Session == "" {
		return launchExtra{}, false
	}
	return best, true
}

// dispatchSession is the identity fs hands the agent. It is derived from the task
// and the clock rather than random, so two dispatches in the same second still
// differ and a human can read which task and when.
func dispatchSession(tid string, now time.Time) string {
	short := strings.TrimPrefix(tid, "t-")
	if len(short) > 8 {
		short = short[:8]
	}
	return fmt.Sprintf("d-%s-%s", short, now.UTC().Format("20060102T150405Z"))
}

// dispatchName is the pane/agent name. herdr caps a name at 32 characters:
// "fs-" + 8 hex + "-" + 6 leaves room.
func dispatchName(tid string, now time.Time) string {
	short := strings.TrimPrefix(tid, "t-")
	if len(short) > 8 {
		short = short[:8]
	}
	return fmt.Sprintf("fs-%s-%s", short, now.UTC().Format("150405"))
}

// dispatchPrompt is what the agent is told. It carries everything the agent needs
// and nothing it should inherit: the identity to claim as, the checks to run, the
// commands to record them with, and where the round ends.
// standardLines states the standard the task carries: the locked document it
// implements and the criteria it covers, or the reason none governs the change.
// The design puts it in the prompt because the reviewer checks the standard the
// work was commissioned against, not the one it would have chosen — and a review
// task inherits both, so this reads the same for either role.
func standardLines(task Task) string {
	var b strings.Builder
	switch {
	case task.Spec != "":
		b.WriteString("The document this work implements is " + task.Spec + ".\n")
		if len(task.AC) == 0 {
			b.WriteString("It records no criteria of its own: the whole document is the standard.\n")
		} else {
			b.WriteString("The criteria it covers:\n")
			for _, ac := range task.AC {
				b.WriteString("   - " + ac + "\n")
			}
		}
		if task.Kind == "review" {
			b.WriteString("Answer the spec slot against that document and those criteria, not against what the developer wrote.\n")
		} else {
			b.WriteString("Read it before you start: it is the contract the review is run against.\n")
		}
	case task.NoSpecReason != "":
		b.WriteString("No locked document governs this change: " + task.NoSpecReason + "\n")
		if task.Kind == "review" {
			b.WriteString("So the spec slot is answered --slot spec --none '<why>', at the commit under review.\n")
		} else {
			b.WriteString("So the review's spec slot is answered --none on that basis. Do not invent a document for it.\n")
		}
	}
	b.WriteString("\n")
	return b.String()
}

// reviewInput is what a reviewer is handed beyond the standard: the work it is
// judging and the verdict the last round ended on. A fixed field list read from
// rows — no transcript, and nothing the developer wrote about itself.
type reviewInput struct {
	Goal    string // the development task's goal
	Tree    string // the commit the developer finished, the one under review
	Prev    string // the commit the round before this one was judged at
	Start   string // the tree the work was claimed at, when this is round one
	Verdict string // fail or blocked, the previous round's word
	Note    string // the reason it gave, verbatim
}

// reviewInputOf assembles the reviewer's input from the rows the dispatch already
// read. The tree and the verdict are facts some row carries; a review that has to
// ask for them is a review that can get them wrong.
func reviewInputOf(rows []memory.Row, ix *memory.Index, now time.Time, task Task) reviewInput {
	if task.Kind != KindReview {
		return reviewInput{}
	}
	ri := reviewInput{}
	if dev, err := loadTask(rows, task.ParentDev); err == nil {
		ri.Goal = dev.Goal
		dones := devDoneDigests(eventsFor(ix, dev.Tid, now))
		if len(dones) > 0 {
			ri.Tree = dones[0]
		}
		if len(dones) > 1 {
			ri.Prev = dones[1]
		}
		ri.Start = ix.ClaimBase(dev.Tid)
	}
	for _, ev := range eventsFor(ix, task.Tid, now) {
		if ev.Role == "review" && (ev.State == "fail" || ev.State == "blocked") {
			ri.Verdict, ri.Note = ev.State, ev.Note
			break
		}
	}
	return ri
}

// devDoneDigests is every tree the developer reported finished, newest first. Two
// of them are what a reviewer needs: the one under review, and the one the round
// before it judged, because the difference between them is the round's change.
func devDoneDigests(events []Evidence) []string {
	var out []string
	for _, ev := range events {
		if ev.Role == "dev" && ev.State == "dev-done" {
			if d := strings.TrimSpace(ev.Digest); d != "" {
				out = append(out, d)
			}
		}
	}
	return out
}

func dispatchPrompt(task Task, project, sid, dir string, path string, in reviewInput) string {
	var b strings.Builder
	b.WriteString("Run this first, in every shell you use: export FS_SESSION=" + sid)
	if path != "" {
		b.WriteString(" MEMSTORE_DB=" + path)
	}
	b.WriteString("\n")
	if path != "" {
		b.WriteString("(A new pane may inherit the launcher's environment, not the caller's, so without it you would claim in a different store.)\n\n")
	}
	b.WriteString("You are working in fs project " + project + ", in " + dir + ", as session " + sid + ".\n\n")
	b.WriteString(standardLines(task))
	if task.Kind == KindReview {
		if in.Goal != "" {
			b.WriteString("The work under review is " + task.ParentDev + ": " + in.Goal + "\n")
		}
		if in.Tree != "" {
			b.WriteString("The tree under review is " + in.Tree + ": the checkout you are in stands at that commit, and every answer names it.\n")
		}
		if in.Verdict != "" {
			b.WriteString("The previous round ended " + in.Verdict + ", verbatim: " + in.Note + "\n")
			b.WriteString("\nThat is the verdict a fresh reviewer reaches for itself: the fail note is what the developer was told to fix, not what you should conclude.\n")
		}
		// The change this round is judged on, named rather than guessed: the round's
		// base is the previous round's tree after a verdict, and the tree the work
		// was claimed at on round one. Neither is the developer's choice.
		base := in.Prev
		if base == "" {
			base = in.Start
		}
		switch {
		case base != "" && base != in.Tree && in.Prev != "":
			b.WriteString("This round's change is `git diff " + base + ".." + in.Tree + "` in this checkout: the last round judged " + base + " and the developer finished " + in.Tree + ".\n")
		case base != "" && base != in.Tree:
			b.WriteString("This round's change is `git diff " + base + ".." + in.Tree + "` in this checkout: the work was claimed at " + base + " and the developer finished " + in.Tree + ".\n")
		case base != "":
			b.WriteString("The developer finished " + in.Tree + ", which is where this work started: no commit changed since, so say so rather than review an empty diff.\n")
		default:
			b.WriteString("No starting tree is on record for this round, so the change has no base fs can name: read the tree against the criteria and the declared checks.\n")
		}
		b.WriteString("\n")
	}
	// The order is not in this message. It is in the rows, where a reader derives it
	// instead of remembering it: the same question — what comes next — is asked of
	// fs plan, so the prompt cannot drift from the rules the way a hand-written
	// sequence does. What follows says what each verb means when the plan names it.
	b.WriteString("1. Ask what to do next: fs plan --project " + project + " --session " + sid + "\n")
	b.WriteString("   It answers from the rows: one command to run, or why there is nothing to run. Run that, then ask again — never two steps from one answer.\n")
	b.WriteString("   The rest of this message says what each verb means when the plan names it. It is not a second order to follow.\n\n")
	b.WriteString("2. Claim your task, when the plan says so: fs claim --project " + project + " --session " + sid + " --task " + task.Tid + "\n")
	if task.Kind == "review" {
		b.WriteString("You are the independent reviewer: you did not write this code and you do not have its author's context. Do not trust the task text; run the checks and decide.\n\n")
		b.WriteString("3. Run every declared check yourself, exactly as declared:\n")
		for _, c := range task.Checks {
			b.WriteString("   - " + c + "\n")
		}
		b.WriteString("\n4. Record each run as you finish it, with its real exit code, against the commit you are reviewing:\n")
		b.WriteString("   fs report --project " + project + " --session " + sid + " --task " + task.Tid +
			" --role review --state pass --command '<the exact command>' --exit <exit code> --digest '<the commit under review>'\n")
		b.WriteString("   Use --state fail when the exit was non-zero. Never report a check you did not run.\n")
		b.WriteString("   --digest is what the gate compares with the developer's dev-done: name the commit you reviewed, and a verdict for a different tree is refused.\n\n")
		// The three questions, one line each, matched to the three slots: the close
		// refuses until each has a passing answer at the reviewed commit, and the
		// reviewer chooses the command that answers it.
		b.WriteString("5. Answer the three questions the close asks, one --slot each, at the same digest. No answer, no close:\n")
		b.WriteString("   spec        are the specs honoured? run the project's own spec check (observe, a test named for an acceptance criterion, or a demo script); when no spec governs this change, record the gap: --slot spec --none '<why>'\n")
		b.WriteString("   tests       are the code and tests good? the declared checks above, and whether the change touched code without a test: say so in --note\n")
		b.WriteString("   regression  did this change break anything? the project's end-to-end suite, or the change's own test at the parent commit (it must fail there) and at this one (it must pass)\n")
		b.WriteString("   fs report --project " + project + " --session " + sid + " --task " + task.Tid +
			" --slot spec|tests|regression --state pass --command '<what answered it>' --exit 0 --digest '<the commit under review>' --note '<one line>'\n\n")
		b.WriteString("6. While you still have reading to do, keep the lease alive: " +
			"fs report --project " + project + " --session " + sid + " --task " + task.Tid +
			" --role review --state progress --note reviewing, at least every 90 s.\n")
		b.WriteString("   If a write is refused because the lease expired, re-run the claim with this same session id: it takes the next round and you can continue.\n\n")
		b.WriteString("7. If every check passed and every question is answered: fs done --project " + project + " --session " + sid + " --task " + task.Tid + ", then stop.\n")
		b.WriteString("   Run it from the directory you reviewed in, not the developer's checkout: the gate refuses a signature made in the directory the developer recorded.\n")
		b.WriteString("   If a check or a question failed: report --state fail with the --slot it answers and a --note saying what is wrong, then stop. Do not fix the code and do not run done: a fresh reviewer gets the next round.\n")
		return b.String()
	}
	b.WriteString("3. Do the work.\n\n")
	b.WriteString("4. Report as you go: fs report --project " + project + " --session " + sid + " --task " + task.Tid +
		" --state progress --note '<where you are>' --digest '<what changed>'. This write is your lease: it lapses 120 s after your newest write, and if it lapses you may re-claim with this same session id.\n\n")
	b.WriteString("5. Run the declared checks yourself before claiming done:\n")
	for _, c := range task.Checks {
		b.WriteString("   - " + c + "\n")
	}
	b.WriteString("\n6. Create its review task; the handover below is refused until it exists: fs add --project " + project +
		" --goal 'review " + task.Tid + "' --review-of " + task.Tid + "\n\n")
	b.WriteString("7. When the work is complete: fs report --project " + project + " --session " + sid + " --task " + task.Tid +
		" --state dev-done --digest '<commit>' --note '<what you changed>'. This does not complete the task, and it is refused without a --digest naming the commit you finished.\n\n")
	b.WriteString("8. Then start the review, which is how your task can close: fs dispatch --project " + project +
		" --task <the review task id> --worktree. You do not review your own work: the reviewer is a fresh session that runs the same checks.\n")
	b.WriteString("   --worktree makes the reviewer's checkout at the commit you reported dev-done with and starts it there. A review dispatched into your own checkout is refused.\n")
	return b.String()
}

// decodeLaunch reads one launch row. There is one reader, because the record's
// shape is the only thing dispatch, reap and status agree on: a second decoder is a
// second definition, and they drift.
func decodeLaunch(r memory.Row) (launchExtra, bool) {
	if r.Kind != memory.KindLaunch {
		return launchExtra{}, false
	}
	var ex launchExtra
	if err := json.Unmarshal([]byte(r.Extra), &ex); err != nil {
		return launchExtra{}, false
	}
	if ex.Task == "" || ex.Session == "" {
		return launchExtra{}, false
	}
	return ex, true
}

// launchExtra is a launch row's extra: what fs started, as whom, and whether the
// agent was ever seen to take the task.
type launchExtra struct {
	Task    string    `json:"task"`
	Session string    `json:"session"`
	Kind    string    `json:"kind"`
	Role    string    `json:"role"`
	Pane    string    `json:"pane,omitempty"`
	Name    string    `json:"name,omitempty"`
	Dir     string    `json:"dir"`
	At      time.Time `json:"at"`
	// CallerPane is the pane that asked for the launch. Empty when no caller was
	// named: fs never invents one.
	CallerPane string `json:"caller_pane,omitempty"`
	// Worktree is true when fs made the directory itself with `git worktree add`.
	// fs removes only what it made, and only while it is clean.
	Worktree bool `json:"worktree,omitempty"`
}

// LaunchRecord is one agent fs started.
type LaunchRecord struct {
	Task    string `json:"task"`
	Session string `json:"session"`
	Kind    string `json:"kind"`
	Role    string `json:"role"`
	Pane    string `json:"pane,omitempty"`
	Name    string `json:"name,omitempty"`
	Dir     string `json:"dir"`
	At      string `json:"at"`
}

// ReapInput is one pass over the agents fs started.
type ReapInput struct {
	Project string // empty: every project
}

// Reaped is one launch and what happened to it.
type Reaped struct {
	Task     string `json:"task"`
	Session  string `json:"session"`
	Pane     string `json:"pane,omitempty"`
	Name     string `json:"name,omitempty"`
	Reason   string `json:"reason"`
	Checkout string `json:"checkout,omitempty"`
}

// ReapResult is the pass.
type ReapResult struct {
	Closed []Reaped `json:"closed"`
	Kept   []Reaped `json:"kept"`
}

// Reap closes the agents fs started whose round is over, and leaves every other
// process alone.
//
// A round is over when the task is closed, when this session's newest review
// verdict is fail or blocked (the round ended with feedback), or when the session's
// lease has lapsed. Working agents are never closed, and neither is a pane fs has
// no record of: fs closes what fs opened. Closing is idempotent — the record stays,
// the process does not — so a second pass finds nothing to do.
func Reap(s *memory.Store, in ReapInput, l Launcher) (ReapResult, error) {
	if in.Project != "" {
		if err := memory.ValidProject(in.Project); err != nil {
			return ReapResult{}, err
		}
	}
	var rows []memory.Row
	var err error
	if in.Project != "" {
		rows, err = s.Rows(memory.Scope(in.Project))
	} else {
		rows, err = s.AllRows()
	}
	if err != nil {
		return ReapResult{}, err
	}
	now := s.Now()

	// One record per (task, session), newest first, so a re-dispatch of the same
	// task under a new session is a separate entry.
	type key struct{ tid, sid string }
	seen := map[key]bool{}
	out := ReapResult{Closed: []Reaped{}, Kept: []Reaped{}}

	byScope := map[string][]memory.Row{}
	for _, r := range rows {
		byScope[r.Scope] = append(byScope[r.Scope], r)
	}
	for _, scope := range launchScopes(byScope) {
		local := byScope[scope]
		ix := memory.NewIndex(local)
		tasks := map[string]Task{}
		for _, t := range allTasks(local) {
			tasks[t.Tid] = t
		}
		live, lerr := l.List()
		if lerr != nil {
			for _, r := range local {
				ex, ok := decodeLaunch(r)
				if !ok {
					continue
				}
				k := key{ex.Task, ex.Session}
				if seen[k] {
					continue
				}
				seen[k] = true
				out.Kept = append(out.Kept, Reaped{Task: ex.Task, Session: ex.Session, Pane: ex.Pane, Name: ex.Name,
					Reason: "cannot see the agents: " + lerr.Error()})
			}
			continue
		}
		for _, r := range local {
			ex, ok := decodeLaunch(r)
			if !ok {
				continue
			}
			k := key{ex.Task, ex.Session}
			if seen[k] {
				continue
			}
			seen[k] = true
			handle := Handle{Pane: ex.Pane, Name: ex.Name, Dir: ex.Dir}
			task, ok := tasks[ex.Task]
			if !ok {
				continue
			}
			status, alive := live[ex.Pane]
			reason := roundOver(task, ix, ex.Session, now)
			switch {
			case !alive:
				// List can miss a pane the launcher still owns: Orca drops a stale
				// handle after a restart but can still kill its pty when asked.
				// Close is idempotent, so ask; a failed close keeps the checkout.
				if cerr := l.Close(handle); cerr != nil {
					out.Kept = append(out.Kept, Reaped{Task: ex.Task, Session: ex.Session, Pane: ex.Pane, Name: ex.Name,
						Reason: "close failed: " + cerr.Error()})
					continue
				}
				out.Closed = append(out.Closed, Reaped{Task: ex.Task, Session: ex.Session, Pane: ex.Pane, Name: ex.Name,
					Reason: "agent gone", Checkout: reapCheckout(tasks, ix, now, ex)})
			case status == StatusWorking:
				out.Kept = append(out.Kept, Reaped{Task: ex.Task, Session: ex.Session, Pane: ex.Pane, Name: ex.Name,
					Reason: "still working"})
			case reason != "":
				if cerr := l.Close(handle); cerr != nil {
					out.Kept = append(out.Kept, Reaped{Task: ex.Task, Session: ex.Session, Pane: ex.Pane, Name: ex.Name,
						Reason: "close failed: " + cerr.Error()})
					continue
				}
				// The pane first, then the directory: a checkout is not removed
				// while a process could still be writing in it.
				out.Closed = append(out.Closed, Reaped{Task: ex.Task, Session: ex.Session, Pane: ex.Pane, Name: ex.Name,
					Reason: reason, Checkout: reapCheckout(tasks, ix, now, ex)})
			default:
				out.Kept = append(out.Kept, Reaped{Task: ex.Task, Session: ex.Session, Pane: ex.Pane, Name: ex.Name,
					Reason: "round still open"})
			}
		}
	}
	return out, nil
}

// reapCheckout answers what became of the review checkout fs made for one launch.
// It removes it when fs made it, it is clean, it still exists and no live claim
// holds the task — and names the reason it stayed otherwise. Empty when there is
// nothing to settle. The path is the one the launch recorded; the repository is
// the development task's, because a checkout belongs to the tree it was cut from.
//
// This is the second of the two sites that remove a checkout. The first is a close.
// A round that ends any other way — a verdict, a lapse, an agent that vanished —
// leaves its directory behind without this, and a leaked directory blocks the next
// dispatch at the same digest, because the path is minted from the commit.
func reapCheckout(tasks map[string]Task, ix *memory.Index, now time.Time, ex launchExtra) string {
	if !ex.Worktree || ex.Dir == "" {
		return ""
	}
	if !exists(ex.Dir) {
		return ""
	}
	if held, ok := ix.Claim(ex.Task); ok && held.Live(now) {
		return "checkout kept: the task is still held"
	}
	repo := ""
	if task, ok := tasks[ex.Task]; ok {
		if dev, ok := tasks[task.ParentDev]; ok {
			repo = dev.ProjectPath
		}
	}
	if repo == "" {
		return fmt.Sprintf("checkout %s kept: the development task records no repository", ex.Dir)
	}
	clean, err := worktreeClean(ex.Dir)
	if err != nil {
		return fmt.Sprintf("checkout %s left in place: %v", ex.Dir, err)
	}
	if !clean {
		return fmt.Sprintf("checkout %s kept: it has uncommitted work", ex.Dir)
	}
	if err := removeWorktree(repo, ex.Dir); err != nil {
		return fmt.Sprintf("checkout %s left in place: %v", ex.Dir, err)
	}
	return "checkout removed"
}

// roundOver names why a launch's round has ended, or "" when it has not. It reads
// facts, never the clock alone: a verdict is a fact, a held claim is a fact, a
// lapsed lease is a fact.
//
// The scan looks past the session's newest word. The gate refuses to close until
// every review question passes, so a question answered `fail` decided the round
// when it was written; a reviewer that then answers the other two and idles has
// still ended its round, and reading only the newest word would leave that pane
// open on a round nobody is working.
//
// A verdict is history once a round has replaced it: written before the claim
// that holds the task now (a reviewer that re-claimed after a lapse is working
// the next round), or before the newest dev-done of the development task it
// reviews (the developer answered it with a new tree). A live claim outranks such
// a verdict for exactly that reason. A completion refusal (`refused`) is not a
// verdict: it says the gate declined to close, not that a check failed, so it
// never ends the round.
func roundOver(task Task, ix *memory.Index, sid string, now time.Time) string {
	if task.done {
		return "task closed"
	}
	held, holds := ix.Claim(task.Tid)
	live := holds && held.Session == sid && held.Live(now)
	if ev, ok := newestNegativeBy(eventsFor(ix, task.Tid, now), sid); ok && !retired(task, ix, ev, held, holds, now) {
		return "round ended: " + ev.State
	}
	if live {
		return ""
	}
	if !holds || held.Session != sid {
		return "no longer holds the task"
	}
	return "lease lapsed"
}

// newestNegativeBy is this session's newest word that ended a round for the worse:
// a verdict, or one review question answered fail or blocked. It scans past the
// newest word, because an answer to another question written later in the same
// round does not undo the failed one.
func newestNegativeBy(events []Evidence, sid string) (Evidence, bool) {
	for _, ev := range events {
		if ev.Session != sid || ev.Role != "review" || !negativeState(ev.State) {
			continue
		}
		return ev, true
	}
	return Evidence{}, false
}

// retired says a negative word belongs to a round that has already been replaced,
// so it is history rather than a reason to close the pane. Two facts retire it: a
// claim written after it, and a newer dev-done on the development task it reviews.
// An undated word is never retired: fs writes one only from rows that carry a date.
func retired(task Task, ix *memory.Index, ev Evidence, held memory.Claim, holds bool, now time.Time) bool {
	if ev.At == nil {
		return false
	}
	if holds && ev.At.Before(held.At) {
		return true
	}
	if task.ParentDev != "" {
		if at := doneAt(eventsFor(ix, task.ParentDev, now)); !at.IsZero() && ev.At.Before(at) {
			return true
		}
	}
	return false
}

// launchScopes orders scopes so two reaps read the same way.
func launchScopes(set map[string][]memory.Row) []string {
	out := make([]string, 0, len(set))
	for k := range set {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
