// Package coord is fs's coordination policy: the task shape, the claim protocol,
// the completion gate and status derivation. It refuses to import memstore —
// every persistent read and write goes through internal/memory, which is the one
// place keys are built and liveness is computed.
package coord

import (
	"bufio"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/flagship-dev/flagship/internal/memory"
)

// The two task kinds. There is no kind column: a task is a review task exactly
// when it names the development task it reviews, which is also the fact a
// completion is gated on.
const (
	KindDev    = "dev"
	KindReview = "review"
)

// bounded evidence. Nothing here stores a transcript, a secret or unbounded tool
// output — only what a reader needs to decide whether a declared check passed.
const (
	maxNote    = 2000
	maxDigest  = 200
	maxCommand = 500
	// maxSpecBytes bounds the read that finds a document's lock marker. The marker
	// is written at the top of a locked document, so a file whose first 64 KiB
	// carry none is not one fs will accept.
	maxSpecBytes = 1 << 16
	maxACs       = 40
	maxAC        = 200
)

// specMarker is the shape the specs lock script writes, and nothing else: a
// commit, a date and a type, on a line of its own. A document that merely talks
// about the marker — this repository's design page does — is not locked, so the
// match is anchored and complete.
var specMarker = regexp.MustCompile(`^<!-- specs:locked:[0-9a-f]+ [0-9-]+ type=[a-z-]+ -->$`)

// Task is one unit of work: the row's identity plus the fields the row carries.
// Session and Round are derived — who holds it now — and are empty on a task
// nobody holds.
type Task struct {
	Tid          string   `json:"task"`
	Kind         string   `json:"kind"`
	Goal         string   `json:"goal"`
	Checks       []string `json:"checks"`
	Spec         string   `json:"spec,omitempty"`
	AC           []string `json:"ac,omitempty"`
	NoSpecReason string   `json:"no_spec_reason,omitempty"`
	ProjectPath  string   `json:"project_path,omitempty"`
	ParentDev    string   `json:"parent_dev,omitempty"`
	GoalHash     string   `json:"goal_hash"`
	Session      string   `json:"session,omitempty"`
	Round        int      `json:"round,omitempty"`

	rowID int64
	at    time.Time
	done  bool
}

// taskExtra is a task row's extra: the four fields the design names, no more.
type taskExtra struct {
	Goal         string   `json:"goal"`
	Checks       []string `json:"checks"`
	Spec         string   `json:"spec,omitempty"`
	AC           []string `json:"ac,omitempty"`
	NoSpecReason string   `json:"no_spec_reason,omitempty"`
	ProjectPath  string   `json:"project_path,omitempty"`
	ParentDev    string   `json:"parent_dev,omitempty"`
	GoalHash     string   `json:"goal_hash"`
}

// AddInput is a user's new task. The user owns intent: goal, project scope,
// acceptance criteria and the checks a reviewer must run.
type AddInput struct {
	Project  string
	Goal     string
	Checks   []string
	Path     string
	ReviewOf string
	// Spec is the locked document the task implements and AC the criteria it
	// covers; NoSpec is the reason no document governs the change. A task names
	// the document and the reason never both, and names one of the two always.
	Spec   string
	AC     []string
	NoSpec string
}

// Add stores one task row and returns it.
//
// Empty and invalid records are refused before any write: no goal, no project
// scope, no declared check. A task no reviewer can check could never be completed
// under the gate, so it is refused here rather than discovered there.
func Add(s *memory.Store, in AddInput) (Task, error) {
	if err := memory.ValidProject(in.Project); err != nil {
		return Task{}, err
	}
	goal := strings.TrimSpace(in.Goal)
	if goal == "" {
		return Task{}, errors.New("no goal: --goal is required")
	}
	scope := memory.Scope(in.Project)

	// A review is a task whose checks are the development task's: the reviewer
	// runs what the task declared, not a set it chose for itself.
	var parent Task
	if in.ReviewOf != "" {
		if err := memory.ValidID("task", in.ReviewOf); err != nil {
			return Task{}, err
		}
		if len(in.Checks) > 0 {
			return Task{}, errors.New("a review task runs the task's declared checks: drop --check, or add a task of its own")
		}
		rows, err := s.Rows(scope)
		if err != nil {
			return Task{}, err
		}
		parent, err = loadTask(rows, in.ReviewOf)
		if err != nil {
			return Task{}, err
		}
		if parent.ParentDev != "" {
			return Task{}, fmt.Errorf("%s is itself a review task; a review reviews development work", parent.Tid)
		}
		if parent.done {
			return Task{}, fmt.Errorf("%s is closed; re-work is a new task", parent.Tid)
		}
		// One open review without a verdict per development task. Review effort is
		// the expensive part of a round, and two open reviews are two equally valid
		// dispatch targets for one verdict: the second reviewer's completion is then
		// refused for holding the wrong task. A review that has recorded a verdict
		// has done its job, so the next round may have its own.
		ix, now := memory.NewIndex(rows), s.Now()
		for _, t := range allTasks(rows) {
			if t.ParentDev != parent.Tid || t.done || hasVerdict(ix, t.Tid, now) {
				continue
			}
			return Task{}, fmt.Errorf("%s already has an open review, %s, with no verdict yet: one round has one review — wait for its verdict, or review the work again in a new task once it has one", parent.Tid, t.Tid)
		}
	}

	path, err := cleanPath(in.Path)
	if err != nil {
		return Task{}, err
	}

	spec, acs, noSpec, err := standardOf(in, parent)
	if err != nil {
		return Task{}, err
	}

	checks, err := cleanChecks(in.Checks)
	if err != nil {
		return Task{}, err
	}
	if parent.Tid != "" {
		checks = parent.Checks
	}
	if len(checks) == 0 {
		return Task{}, errors.New("no declared check: --check is required, because a task no reviewer can check cannot be completed")
	}

	task := Task{
		Tid:          newTid(),
		Kind:         KindDev,
		Goal:         goal,
		Checks:       checks,
		Spec:         spec,
		AC:           acs,
		NoSpecReason: noSpec,
		ProjectPath:  path,
		ParentDev:    parent.Tid,
		GoalHash:     hash(goal),
	}
	if task.ParentDev != "" {
		task.Kind = KindReview
	}
	extra, err := json.Marshal(taskExtra{
		Goal: task.Goal, Checks: task.Checks,
		Spec: task.Spec, AC: task.AC, NoSpecReason: task.NoSpecReason,
		ProjectPath: task.ProjectPath, ParentDev: task.ParentDev, GoalHash: task.GoalHash,
	})
	if err != nil {
		return Task{}, err
	}
	if err := s.PutTask(scope, task.Tid, task.Goal, string(extra)); err != nil {
		if errors.Is(err, memory.ErrDuplicate) {
			return Task{}, fmt.Errorf("task id %s is already taken; retry", task.Tid)
		}
		return Task{}, err
	}
	task.at = s.Now()
	return task, nil
}

// cleanPath records where a task's work runs as a path any reader can use. A
// relative path is resolved against whoever happened to run the command, so `.`
// records nothing at all: name the directory once, absolutely, at write time.
func cleanPath(path string) (string, error) {
	path = strings.TrimSpace(path)
	if path == "" {
		return "", nil
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", fmt.Errorf("path %q cannot be resolved: %w", path, err)
	}
	return abs, nil
}

// cleanChecks trims the declared checks and refuses an entry that is not one, so
// a blank --check cannot stand in for a check the reviewer would run.
func cleanChecks(checks []string) ([]string, error) {
	out := make([]string, 0, len(checks))
	for _, c := range checks {
		c = strings.TrimSpace(c)
		if c == "" {
			return nil, errors.New("a declared check is empty")
		}
		if len(c) > maxCommand {
			return nil, fmt.Errorf("declared check is %d bytes; the cap is %d", len(c), maxCommand)
		}
		out = append(out, c)
	}
	return out, nil
}

// decodeTask turns one task row into a task.
func decodeTask(r memory.Row) (Task, error) {
	tid, ok := memory.ParseTask(r.OriginID)
	if !ok {
		return Task{}, fmt.Errorf("task row %q names no task", r.OriginID)
	}
	var ex taskExtra
	if err := json.Unmarshal([]byte(r.Extra), &ex); err != nil {
		return Task{}, fmt.Errorf("task %s: unreadable row: %w", tid, err)
	}
	return Task{
		Tid:          tid,
		Kind:         kindOf(ex.ParentDev),
		Goal:         ex.Goal,
		Checks:       ex.Checks,
		Spec:         ex.Spec,
		AC:           ex.AC,
		NoSpecReason: ex.NoSpecReason,
		ProjectPath:  ex.ProjectPath,
		ParentDev:    ex.ParentDev,
		GoalHash:     ex.GoalHash,
		rowID:        r.ID,
		at:           r.Ts,
		done:         r.Closed,
	}, nil
}

// loadTask finds and decodes one task row.
func loadTask(rows []memory.Row, tid string) (Task, error) {
	for _, r := range rows {
		if r.Kind != memory.KindTask {
			continue
		}
		if got, _ := memory.ParseTask(r.OriginID); got == tid {
			return decodeTask(r)
		}
	}
	return Task{}, fmt.Errorf("no task %s in this project", tid)
}

// allTasks decodes every task row in a listing, oldest first, so an eligible
// queue is first-come. One pass: a listing is decoded once, not once per task.
func allTasks(rows []memory.Row) []Task {
	var out []Task
	for _, r := range rows {
		if r.Kind != memory.KindTask {
			continue
		}
		t, err := decodeTask(r)
		if err != nil {
			continue
		}
		out = append(out, t)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].at.Equal(out[j].at) {
			return out[i].Tid < out[j].Tid
		}
		return out[i].at.Before(out[j].at)
	})
	return out
}

// kindOf names a task's kind from the one fact that decides it.
func kindOf(parentDev string) string {
	if parentDev != "" {
		return KindReview
	}
	return KindDev
}

// hasReviewTask reports whether any task names this development task as the work
// it reviews. It reads task rows, not history: a review that was closed by a
// completion is still the review this round had, and refusing to record a
// handover that happened would not make it unhappen.
func hasReviewTask(rows []memory.Row, devTid string) bool {
	for _, r := range rows {
		if r.Kind != memory.KindTask {
			continue
		}
		t, err := decodeTask(r)
		if err != nil {
			continue
		}
		if t.ParentDev == devTid {
			return true
		}
	}
	return false
}

// hasVerdict reports whether a review task carries a reviewer's verdict: a pass,
// fail or blocked report from the review role. A review with no verdict is the
// one ready signal a round has, and a second one would be a second review of the
// same round. An answer to one of the three review questions is not a verdict on
// the round: the declared checks decide that, so a slot answer is skipped here.
func hasVerdict(ix *memory.Index, tid string, now time.Time) bool {
	for _, ev := range eventsFor(ix, tid, now) {
		if ev.Role != "review" || ev.Slot != "" {
			continue
		}
		if ev.State == "pass" || ev.State == "fail" || ev.State == "blocked" {
			return true
		}
	}
	return false
}

// newTid mints a task identity. It is random rather than sequential because two
// users of the same memstore must never mint the same one.
func newTid() string {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		// A weak id would be worse than no task: crypto/rand failing means the
		// process cannot name new work safely, so this is a refusal, not a
		// fallback to the clock.
		panic("coord: no randomness for a task id: " + err.Error())
	}
	return "t-" + hex.EncodeToString(b[:])
}

// hash is the goal's digest, recorded so two tasks claiming one goal are visible
// as such without copying the text twice.
func hash(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

// standardOf answers the standard a task is written against: the locked document
// and the criteria it covers, or the reason it implements none — exactly one of
// the two. A review task names neither, because it inherits both from the
// development task it reviews: the reviewer checks the standard the work was
// commissioned against, not one it chose for itself.
func standardOf(in AddInput, parent Task) (string, []string, string, error) {
	if parent.Tid != "" {
		if strings.TrimSpace(in.Spec) != "" || len(in.AC) > 0 || strings.TrimSpace(in.NoSpec) != "" {
			return "", nil, "", fmt.Errorf("a review inherits the standard of %s: drop --spec, --ac and --none", parent.Tid)
		}
		return parent.Spec, parent.AC, parent.NoSpecReason, nil
	}

	spec, err := cleanSpec(in.Spec)
	if err != nil {
		return "", nil, "", err
	}
	noSpec := strings.TrimSpace(in.NoSpec)
	if len(noSpec) > maxNote {
		return "", nil, "", fmt.Errorf("--none is %d bytes; the cap is %d", len(noSpec), maxNote)
	}
	if spec != "" && noSpec != "" {
		return "", nil, "", errors.New("a task names the document it implements or the reason it has none, never both")
	}
	if spec == "" && noSpec == "" {
		return "", nil, "", errors.New("no standard: name the locked document with --spec and the criteria it covers with --ac, or say why no document governs the change with --none")
	}
	acs, err := cleanACs(in.AC)
	if err != nil {
		return "", nil, "", err
	}
	if noSpec != "" && len(acs) > 0 {
		return "", nil, "", errors.New("--ac names criteria of a document; a task that records no document has none")
	}
	return spec, acs, noSpec, nil
}

// cleanSpec refuses a document fs cannot vouch for at write time: it must be
// absolute, it must exist, and it must carry the lock marker the specs regime
// writes. The marker is another regime's format and the only line of it fs reads;
// reading it once, here, is what makes "locked" mean something at the moment a
// task is written. It is not re-read later.
func cleanSpec(path string) (string, error) {
	path = strings.TrimSpace(path)
	if path == "" {
		return "", nil
	}
	if !filepath.IsAbs(path) {
		return "", fmt.Errorf("document %q is relative: name the locked document absolutely, so it means the same file to every reader", path)
	}
	path = filepath.Clean(path)
	f, err := os.Open(path)
	if err != nil {
		return "", fmt.Errorf("document %q cannot be read: %w", path, err)
	}
	defer f.Close()
	sc := bufio.NewScanner(io.LimitReader(f, maxSpecBytes))
	for sc.Scan() {
		if specMarker.MatchString(strings.TrimRight(sc.Text(), "\r")) {
			return path, nil
		}
	}
	if err := sc.Err(); err != nil {
		return "", fmt.Errorf("document %q cannot be read: %w", path, err)
	}
	return "", fmt.Errorf("document %q carries no specs:locked: marker: fs records a standard only when it was signed", path)
}

// cleanACs trims the criteria the task covers and refuses an entry that names
// nothing, so a blank --ac cannot stand in for a criterion a reviewer would check.
func cleanACs(acs []string) ([]string, error) {
	out := make([]string, 0, len(acs))
	seen := make(map[string]bool, len(acs))
	for _, a := range acs {
		a = strings.TrimSpace(a)
		if a == "" {
			return nil, errors.New("an acceptance criterion is empty")
		}
		if len(a) > maxAC {
			return nil, fmt.Errorf("acceptance criterion %d bytes long; the cap is %d", len(a), maxAC)
		}
		if seen[a] {
			return nil, fmt.Errorf("acceptance criterion %q is named twice", a)
		}
		seen[a] = true
		out = append(out, a)
	}
	if len(out) > maxACs {
		return nil, fmt.Errorf("%d acceptance criteria; the cap is %d", len(out), maxACs)
	}
	return out, nil
}
