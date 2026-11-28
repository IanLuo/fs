package coord

import (
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/flagship-dev/flagship/internal/memory"
)

// claimAttempts bounds the retry loop. A retry exists for one reason only: a
// lost race on the claim key means the read that preceded it was stale, and a
// fresher read may show a different fact. Three attempts is enough to lose to a
// real holder and say so.
const claimAttempts = 3

// ClaimInput is one agent asking for one task.
type ClaimInput struct {
	Project string
	Session string
	Task    string
}

// Claim binds a session to one task and holds it.
//
// The protocol, in order, and the order is the safety argument:
//
//  0. Reads only: which task, and did fs start this session for it? A session
//     with no launch record for the task is refused here — before the bind — so a
//     typo, or an identity fs never handed out, does not spend a session. With no
//     task named, the task is the one the session's launch record names. Nothing
//     here decides the claim.
//  1. Put `session:<sid>`. Duplicate means the session is spent: refuse, write
//     nothing else, name the task it is already bound to.
//  2. Read the task's rows. The current round is the highest seen.
//  3. Live by another session: refuse, naming the holder and when it lapses.
//  4. Live by me: already mine, success — the report that follows keeps it alive.
//  5. Otherwise Put `claim:<tid>:<round+1>`. Duplicate means another racer won;
//     retry from 2. A stale read may cost a refusal and a retry; it can never
//     produce two winners, because the decision is memstore's refusal and not a
//     comparison fs makes.
//
// A failure after step 1 leaves the session burned and holding nothing. That is
// safe and accepted: the harness starts a new session.
func Claim(s *memory.Store, in ClaimInput) (Task, error) {
	if err := memory.ValidProject(in.Project); err != nil {
		return Task{}, err
	}
	if err := memory.ValidID("session", in.Session); err != nil {
		return Task{}, err
	}
	if in.Task != "" {
		if err := memory.ValidID("task", in.Task); err != nil {
			return Task{}, err
		}
	}
	scope := memory.Scope(in.Project)

	for attempt := 0; attempt < claimAttempts; attempt++ {
		rows, err := s.Rows(scope)
		if err != nil {
			return Task{}, err
		}
		ix := memory.NewIndex(rows)
		now := s.Now()

		// Step 0 — reads only: which task, and did fs start this session for it?
		// The bind is the point of no return for an identity, so the launch record
		// is checked first: a session fs never dispatched cannot hold work.
		tid := in.Task
		bound, isBound := ix.Binding(in.Session)
		if isBound {
			if tid != "" && tid != bound {
				return Task{}, fmt.Errorf("session %s is bound to task %s; it cannot touch %s", in.Session, bound, tid)
			}
			tid = bound
		} else if tid == "" {
			launched := launchedTasks(rows, in.Session)
			switch len(launched) {
			case 0:
				return Task{}, fmt.Errorf("session %s has no launch record: dispatch starts the agent that claims work", in.Session)
			case 1:
				tid = launched[0]
			default:
				return Task{}, fmt.Errorf("session %s has launch records for %d tasks (%s); a session claims the one task it was dispatched for",
					in.Session, len(launched), strings.Join(launched, ", "))
			}
		}
		if !launchedFor(rows, tid, in.Session) {
			return Task{}, fmt.Errorf("session %s has no launch record for task %s: only a session fs dispatched for a task can claim it", in.Session, tid)
		}
		task, err := loadTask(rows, tid)
		if err != nil {
			return Task{}, err
		}
		if task.done {
			return Task{}, fmt.Errorf("task %s is closed; re-work is a new task", tid)
		}

		// Step 1 — the bind. A session is spent by construction: this row's key is
		// unique inside memstore's transaction, so a second task for one identity
		// is refused even under a race, with no check for fs to forget.
		if !isBound {
			if err := s.PutBind(scope, in.Session, tid); err != nil {
				if errors.Is(err, memory.ErrDuplicate) {
					// Losing the bind is how fs learns another write landed, so the
					// index in hand is stale by construction: the binding is re-read to
					// name the task, and a binding still unseen is reported unnamed
					// rather than as task "".
					if fresh, err := s.Rows(scope); err == nil {
						if other, ok := memory.NewIndex(fresh).Binding(in.Session); ok {
							return Task{}, fmt.Errorf("session %s is already spent on task %s; one identity holds one task", in.Session, other)
						}
					}
					return Task{}, fmt.Errorf("session %s is already spent; one identity holds one task", in.Session)
				}
				return Task{}, err
			}
			// The bind is a write, and a liveness answer is made of rows: re-read
			// rather than reason about a listing that predates it.
			if rows, err = s.Rows(scope); err != nil {
				return Task{}, err
			}
			ix = memory.NewIndex(rows)
		}

		// Steps 2–4 — who holds it, and is that holder still writing?
		round := 0
		if held, ok := ix.Claim(tid); ok {
			round = held.Round
			if held.Live(now) {
				if held.Session == in.Session {
					task.Session, task.Round = in.Session, held.Round
					return task, nil
				}
				return Task{}, fmt.Errorf("task %s is held by session %s until %s",
					tid, held.Session, held.Expires().UTC().Format(time.RFC3339))
			}
		}

		// Step 5 — the arbiter.
		if err := s.PutClaim(scope, tid, in.Session, round+1, claimBase(task)); err != nil {
			if errors.Is(err, memory.ErrDuplicate) {
				continue
			}
			return Task{}, err
		}
		task.Session, task.Round = in.Session, round+1
		return task, nil
	}
	return Task{}, fmt.Errorf("session %s lost the claim three times to other sessions; nothing was held", in.Session)
}

// launchedFor reports whether fs recorded starting session sid for task tid. The
// key is the record — launch:<tid>:<sid> — so a row counts even when its extra
// cannot be read: the claim needs the fact, not the details.
func launchedFor(rows []memory.Row, tid, sid string) bool {
	for _, r := range rows {
		if r.Kind == memory.KindLaunch && r.Task() == tid && r.Session() == sid {
			return true
		}
	}
	return false
}

// launchedTasks returns the tasks fs recorded a launch for under sid, sorted so a
// refusal that names them reads the same twice.
func launchedTasks(rows []memory.Row, sid string) []string {
	var out []string
	for _, r := range rows {
		if r.Kind == memory.KindLaunch && r.Session() == sid {
			if tid := r.Task(); tid != "" {
				out = append(out, tid)
			}
		}
	}
	sort.Strings(out)
	return out
}

// claimBase is the tree the work starts from: the checkout's HEAD, read as the
// claim is written. It is the only moment fs can see that starting point without
// asking the developer — by dev-done the change is committed and the start is
// behind it — and a reviewer's diff needs both ends.
//
// Best effort by design. A claim is the hot safety path and a repository is not
// its business: no path, a relative one, a directory that is not a repository or a
// git that cannot answer leaves the base empty, and the round names no diff. An
// empty base is a smaller loss than a claim refused over a missing git.
func claimBase(task Task) string {
	if task.Kind == KindReview || task.ProjectPath == "" || !filepath.IsAbs(task.ProjectPath) {
		return ""
	}
	out, err := runGit(task.ProjectPath, "rev-parse", "HEAD")
	if err != nil {
		return ""
	}
	return strings.TrimSpace(out)
}

// hold refuses unless session sid is bound to tid and still holds it. Every
// task-affecting agent verb runs this before it writes, so a session bound to A
// cannot write to B, and a session whose lease lapsed cannot write at all.
func hold(ix *memory.Index, sid, tid string, now time.Time) error {
	bound, ok := ix.Binding(sid)
	if !ok {
		return fmt.Errorf("session %s holds no task; claim one first", sid)
	}
	if bound != tid {
		return fmt.Errorf("session %s is bound to task %s; it cannot write to %s", sid, bound, tid)
	}
	held, ok := ix.Claim(tid)
	if !ok {
		return fmt.Errorf("task %s has no claim; nothing holds it", tid)
	}
	if held.Session != sid {
		return fmt.Errorf("task %s is held by session %s", tid, held.Session)
	}
	if !held.Live(now) {
		return fmt.Errorf("session %s's lease on task %s expired at %s; it may no longer write",
			sid, tid, held.Expires().UTC().Format(time.RFC3339))
	}
	return nil
}

// ReportInput is one progress report from the session that holds the task —
// including a reviewer recording the result of a check it ran itself.
type ReportInput struct {
	Project string
	Session string
	Task    string
	State   string
	Role    string
	Command string
	Exit    *int
	Digest  string
	Note    string
	// Slot is the review question this report answers: spec, tests or regression.
	// Empty on every report that answers no question.
	Slot string
	// None is the reason a spec slot has no governing spec. It is the --none flag:
	// a gap recorded on purpose, instead of a run nobody made.
	None string
}

// stateClosed is written by the completion gate and never by a caller: it is the
// record that a round ended, when, and where the reviewer signed from. It is not in
// `states`, because a caller that could report a close could close a round without
// passing the gate.
const stateClosed = "closed"

// The states a report may carry, and the roles that may report. Both are closed
// sets: a typo is refused rather than stored as a state no reader understands.
var (
	states = map[string]bool{
		"progress": true, // work is moving
		"dev-done": true, // the development work is finished; the task is not complete
		"pass":     true, // a check was run and passed
		"fail":     true, // a check was run and failed
		"blocked":  true, // something outside the task stops it
		"refused":  true, // the completion gate declined to close; not a verdict
	}
	roles = map[string]bool{
		"dev":     true, // the session working the task
		"review":  true, // an independent reviewer's run of a check
		"runtime": true, // a harness observing process lifecycle
	}
	// verdictStates are the reports that judge a round: a reviewer's verdict, and
	// the gate's refusal to close on one. Those rows carry the round the claim held,
	// so "this was round 4" is a fact of the record rather than an inference from
	// timestamps. progress and dev-done describe work inside a round and carry no
	// round; a row written before this field reads as no round recorded.
	verdictStates = map[string]bool{
		"pass":    true,
		"fail":    true,
		"blocked": true,
		"refused": true,
	}
)

// eventExtra is a report row's extra: the fields the design names, plus the round a
// verdict judged and the review question a slot answer answers.
type eventExtra struct {
	State   string `json:"state"`
	Role    string `json:"role"`
	Command string `json:"command,omitempty"`
	Exit    *int   `json:"exit,omitempty"`
	Digest  string `json:"digest,omitempty"`
	Note    string `json:"note,omitempty"`
	Round   int    `json:"round,omitempty"`
	Slot    string `json:"slot,omitempty"`
}

// Evidence is one recorded report as a reader sees it: what happened, who said
// so, when, and how stale that is.
type Evidence struct {
	State   string `json:"state"`
	Role    string `json:"role"`
	Command string `json:"command,omitempty"`
	Exit    *int   `json:"exit,omitempty"`
	Digest  string `json:"digest,omitempty"`
	Note    string `json:"note,omitempty"`
	// Round is the round of the claim that wrote this verdict or refusal. Empty on
	// the reports that describe work inside a round, and on rows older than it.
	Round int `json:"round,omitempty"`
	// Slot is the review question this row answers, when it answers one. A reader
	// can then see that the specs were honoured, the tests were good and nothing
	// broke, without asking the reviewer.
	Slot    string     `json:"slot,omitempty"`
	Session string     `json:"session"`
	At      *time.Time `json:"at,omitempty"`
	Age     *float64   `json:"age_seconds,omitempty"`

	// index is the row's per-session report number. It orders two reports that
	// share a timestamp, so "the newest run of a check" is a fact and not an
	// accident of sort order.
	index int
}

// Report appends one report for the session that holds the task. The write is
// also the keepalive: there is no renew verb and no heartbeat row, so a session
// that is working is a session that is writing.
func Report(s *memory.Store, in ReportInput) (Evidence, error) {
	if err := memory.ValidProject(in.Project); err != nil {
		return Evidence{}, err
	}
	if err := memory.ValidID("session", in.Session); err != nil {
		return Evidence{}, err
	}
	if err := memory.ValidID("task", in.Task); err != nil {
		return Evidence{}, err
	}
	// One normalisation, at write time: a digest is compared as recorded, with no
	// abbreviation folding, so what a reader sees is what the gate compared.
	in.Digest = strings.TrimSpace(in.Digest)
	if err := validateSlot(&in); err != nil {
		return Evidence{}, err
	}
	if in.State != stateNone && !states[in.State] {
		return Evidence{}, fmt.Errorf("unknown state %q: one of progress, dev-done, pass, fail, blocked, refused", in.State)
	}
	// A role that was given is one of the three, or a refusal. An omitted role is
	// derived from the task below: the work says who is reporting it, and a verdict
	// written under the wrong role is one the gate cannot see.
	if in.Role != "" && !roles[in.Role] {
		return Evidence{}, fmt.Errorf("unknown role %q: one of dev, review, runtime", in.Role)
	}
	if in.Command != "" && in.Exit == nil {
		return Evidence{}, fmt.Errorf("check %q has no exit code: a check without its result is not evidence", in.Command)
	}
	if in.Command == "" && in.Exit != nil {
		return Evidence{}, fmt.Errorf("an exit code needs the command it came from")
	}
	if in.Exit != nil && (*in.Exit < 0 || *in.Exit > 255) {
		return Evidence{}, fmt.Errorf("exit %d is not a process exit code", *in.Exit)
	}
	if len(in.Command) > maxCommand {
		return Evidence{}, fmt.Errorf("command is %d bytes; the cap is %d", len(in.Command), maxCommand)
	}
	if len(in.Digest) > maxDigest {
		return Evidence{}, fmt.Errorf("digest is %d bytes; the cap is %d", len(in.Digest), maxDigest)
	}
	if len(in.Note) > maxNote {
		return Evidence{}, fmt.Errorf("note is %d bytes; the cap is %d", len(in.Note), maxNote)
	}

	scope := memory.Scope(in.Project)
	rows, err := s.Rows(scope)
	if err != nil {
		return Evidence{}, err
	}
	now := s.Now()
	ix := memory.NewIndex(rows)
	if err := hold(ix, in.Session, in.Task, now); err != nil {
		return Evidence{}, err
	}
	task, err := loadTask(rows, in.Task)
	if err != nil {
		return Evidence{}, err
	}
	// Is this a review question, or a report on work in progress? A slot is the
	// review's question, and a slot recorded on development work answers nothing:
	// the gate reads slots on the review task.
	if in.Slot != "" && task.Kind == KindDev {
		return Evidence{}, fmt.Errorf("%s is development work: a slot is a review question — record it on the review task", task.Tid)
	}
	if err := slotMatchesTheStandard(task, in); err != nil {
		return Evidence{}, err
	}
	// The role follows the task when the caller named none: a hand-run reviewer that
	// omits --role still records a verdict the gate can read. A role the caller named
	// is respected, because the harness's runtime observations name themselves.
	if in.Role == "" {
		in.Role = roleOf(task)
	}
	// A development task's dev-done is the handover to review, so it is refused
	// until the review task exists. The refusal is the point: without it a round
	// stalls where nobody looks, because a task at dev-done and a task being
	// worked read the same from outside until someone remembers the review is
	// owed. The message names the verb that fixes it.
	if in.State == "dev-done" {
		if task.ParentDev == "" && !hasReviewTask(rows, task.Tid) {
			return Evidence{}, fmt.Errorf("no review task for %s: a development task reports dev-done only once its review exists — run `fs add --project %s --goal 'review %s' --review-of %s`",
				task.Tid, in.Project, task.Tid, task.Tid)
		}
		// A dev-done names the tree it finished: the review is a judgement about one
		// commit, and a verdict that cannot name it answers "which change did this
		// pass bless?" with nothing.
		if in.Digest == "" {
			return Evidence{}, fmt.Errorf("no digest: a dev-done names the tree it finished (`--digest <commit>`), so the review can name what it judged")
		}
	}
	round := roundOf(ix, in.Task, in.State)
	extra, err := json.Marshal(eventExtra{
		State: in.State, Role: in.Role, Command: in.Command,
		Exit: in.Exit, Digest: in.Digest, Note: in.Note, Round: round,
		Slot: in.Slot,
	})
	if err != nil {
		return Evidence{}, err
	}
	text := in.State
	if in.Command != "" {
		text = fmt.Sprintf("%s: %s (exit %d)", in.State, in.Command, *in.Exit)
	} else if in.Note != "" {
		text = in.State + ": " + in.Note
	}
	if err := s.PutEvent(scope, in.Task, in.Session, ix.MaxEvent(in.Task, in.Session)+1, text, string(extra)); err != nil {
		if errors.Is(err, memory.ErrDuplicate) {
			return Evidence{}, fmt.Errorf("this report was already recorded; re-run the command rather than repeating it")
		}
		return Evidence{}, err
	}
	at := now
	return Evidence{
		State: in.State, Role: in.Role, Command: in.Command, Exit: in.Exit,
		Digest: in.Digest, Note: in.Note, Session: in.Session, At: &at, Round: round,
		Slot: in.Slot,
	}, nil
}

// slotMatchesTheStandard refuses an answer the task's own standard rules out: a
// task that named a document cannot record that none governs it, and a task that
// recorded no document cannot answer the spec question with a verdict. Whether a
// spec governs the change is a fact the task carries, so the task decides it, not
// the reviewer's judgement about it — otherwise the standard a task was
// commissioned against can be answered away, and the gate would call that passed.
// A task written before the standard existed carries neither field, so neither
// refusal fires for it: the rule binds the answers of a task that named one.
func slotMatchesTheStandard(task Task, in ReportInput) error {
	switch {
	case in.None != "" && task.Spec != "":
		return fmt.Errorf("%s names a locked document (%s): answer the spec slot with --state pass or --state fail against it, not --none", task.Tid, task.Spec)
	case in.Slot == slotSpec && in.State != stateNone && task.NoSpecReason != "":
		return fmt.Errorf("%s records no governing document (%s): answer the spec slot with --none '<why>', not --state %s", task.Tid, task.NoSpecReason, in.State)
	}
	return nil
}

// validateSlot checks the one flag combination that turns a report into a review
// answer, and its one exception. It runs before any read, because a malformed
// answer is a command-line error, not a fact about a task.
func validateSlot(in *ReportInput) error {
	if in.Slot != "" && !isReviewSlot(in.Slot) {
		return fmt.Errorf("unknown slot %q: one of spec, tests, regression", in.Slot)
	}
	if in.State == stateNone && in.None == "" {
		return errors.New("--state none is not reported directly: a spec slot no spec governs is recorded as --slot spec --none '<why>'")
	}
	if in.None != "" {
		if in.Slot != slotSpec {
			return fmt.Errorf("--none records that no spec governs the change, so it answers --slot spec, not %q", in.Slot)
		}
		if in.State != "" {
			return errors.New("--none is the answer for the spec slot: drop --state")
		}
		if in.Command != "" || in.Exit != nil {
			return errors.New("--none records that no check answered the spec question: drop --command and --exit")
		}
		if in.Note != "" {
			return errors.New("--none carries its reason: drop --note")
		}
		in.State, in.Note = stateNone, in.None
	}
	if in.Slot == "" {
		return nil
	}
	// A question is answered by a pass or a fail, so a question that failed is
	// named as failed rather than left to look unanswered.
	if in.State != "pass" && in.State != "fail" && in.State != stateNone {
		return fmt.Errorf("slot %s is answered by --state pass or --state fail (or --none for spec), not %q", in.Slot, in.State)
	}
	// A question answers a change: an answer that names no tree cannot be compared
	// with the tree the developer finished, so it is refused here.
	if in.Digest == "" {
		return fmt.Errorf("slot %s names no tree: record --digest <the commit under review>", in.Slot)
	}
	if in.Role != "" && in.Role != "review" {
		return fmt.Errorf("slot %s is the review's question: record it with --role review", in.Slot)
	}
	return nil
}

// roleOf names the role a report belongs to when the caller did not say. The session
// holding a review task is the reviewer, and the session holding development work is
// the developer: the role is read from the task, never guessed from the state, because
// a pass recorded under the wrong role is a verdict the gate cannot see.
func roleOf(t Task) string {
	if t.Kind == KindReview {
		return "review"
	}
	return "dev"
}

// roundOf is the round a report belongs to, when the report is one a round is known
// by. The claim rows already carry it — every racer of one round builds the same key
// — so a verdict names the round it judged without a second record of the round.
func roundOf(ix *memory.Index, tid, state string) int {
	if !verdictStates[state] {
		return 0
	}
	held, ok := ix.Claim(tid)
	if !ok {
		return 0
	}
	return held.Round
}

// eventsFor decodes every report on one task, newest first, with each one's age
// against now. Bounded: a listing carries at most maxEvidence of them.
func eventsFor(ix *memory.Index, tid string, now time.Time) []Evidence {
	var out []Evidence
	for _, r := range ix.Events(tid) {
		var ex eventExtra
		if err := json.Unmarshal([]byte(r.Extra), &ex); err != nil {
			continue
		}
		sid, _ := memory.ParseSession(r.OriginID)
		idx, _ := memory.ParseEventIndex(r.OriginID)
		at := r.Ts
		age := now.Sub(at).Seconds()
		out = append(out, Evidence{
			State: ex.State, Role: ex.Role, Command: ex.Command, Exit: ex.Exit,
			Digest: ex.Digest, Note: ex.Note, Round: ex.Round, Slot: ex.Slot,
			Session: sid, At: &at, Age: &age,
			index: idx,
		})
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].At.Equal(*out[j].At) {
			return out[i].At.After(*out[j].At)
		}
		if out[i].index != out[j].index {
			return out[i].index > out[j].index
		}
		return out[i].Session < out[j].Session
	})
	if len(out) > maxEvidence {
		out = out[:maxEvidence]
	}
	return out
}
