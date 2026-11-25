package coord_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/flagship-dev/flagship/internal/coord"
	"github.com/flagship-dev/flagship/internal/memory"
)

// TestAddRecordsATask is AC1's happy path: a valid scope and a non-empty goal with
// acceptance criteria become one row, and the caller gets its identifier.
func TestAddRecordsATask(t *testing.T) {
	s, _ := open(t)
	task, err := coord.Add(s, coord.AddInput{
		NoSpec:  noSpecFixture,
		Project: "p", Goal: "ship the rebuild", Checks: []string{"go test ./...", "go vet ./..."},
		Path: "/tmp/wt",
	})
	if err != nil {
		t.Fatalf("add: %v", err)
	}
	if task.Tid == "" || task.Kind != coord.KindDev {
		t.Fatalf("task = %+v, want a dev task with an id", task)
	}
	if len(task.Checks) != 2 || task.GoalHash == "" {
		t.Fatalf("task = %+v, want two checks and a goal digest", task)
	}
	rs := rows(t, s, "p")
	if countKind(rs, memory.KindTask) != 1 {
		t.Fatalf("task rows = %d, want 1", countKind(rs, memory.KindTask))
	}
}

// TestAddRecordsAnAbsolutePath: a task records where its work runs, so a reader
// standing anywhere can use it. `.` records nothing — it means whatever directory
// the reader happens to be in — so the path is resolved when the task is written.
func TestAddRecordsAnAbsolutePath(t *testing.T) {
	s, _ := open(t)
	task, err := coord.Add(s, coord.AddInput{
		NoSpec:  noSpecFixture,
		Project: "p", Goal: "g", Checks: []string{"true"}, Path: ".",
	})
	if err != nil {
		t.Fatalf("add: %v", err)
	}
	if !filepath.IsAbs(task.ProjectPath) || task.ProjectPath == "." {
		t.Fatalf("project_path = %q, want the absolute directory, not a dot", task.ProjectPath)
	}
	// No path stays no path: an empty field is not invented.
	bare, err := coord.Add(s, coord.AddInput{
		NoSpec: noSpecFixture, Project: "p", Goal: "g2", Checks: []string{"true"}})
	if err != nil {
		t.Fatalf("add: %v", err)
	}
	if bare.ProjectPath != "" {
		t.Fatalf("project_path = %q, want empty when no path was given", bare.ProjectPath)
	}
}

// TestAddRefusesEmptyRecords is AC1's other half, and the rule from the design's
// data model: an empty record is refused before any write, so a refusal leaves no
// trace to clean up.
func TestAddRefusesEmptyRecords(t *testing.T) {
	s, _ := open(t)
	cases := []struct {
		name string
		in   coord.AddInput
		want string
	}{
		{"no goal", coord.AddInput{
			NoSpec: noSpecFixture, Project: "p", Checks: []string{"true"}}, "no goal"},
		{"blank goal", coord.AddInput{
			NoSpec: noSpecFixture, Project: "p", Goal: "   ", Checks: []string{"true"}}, "no goal"},
		{"no project", coord.AddInput{
			NoSpec: noSpecFixture, Goal: "g", Checks: []string{"true"}}, "project"},
		{"no check", coord.AddInput{
			NoSpec: noSpecFixture, Project: "p", Goal: "g"}, "no declared check"},
		{"blank check", coord.AddInput{
			NoSpec: noSpecFixture, Project: "p", Goal: "g", Checks: []string{" "}}, "empty"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, err := coord.Add(s, c.in)
			if err == nil {
				t.Fatal("refused record was accepted")
			}
			if !strings.Contains(err.Error(), c.want) {
				t.Fatalf("error = %q, want it to name %q", err, c.want)
			}
		})
	}
	rs, err := s.AllRows()
	if err != nil {
		t.Fatal(err)
	}
	if len(rs) != 0 {
		t.Fatalf("%d rows exist after every add was refused; a refusal must write nothing", len(rs))
	}
}

// TestReviewTaskRunsTheDeclaredChecks: a review is a distinct task in the same
// scope whose checks are the development task's, not a set it chose for itself.
func TestReviewTaskRunsTheDeclaredChecks(t *testing.T) {
	s, _ := open(t)
	dev := add(t, s, "p")

	review := addReview(t, s, "p", dev.Tid)
	if review.Kind != coord.KindReview || review.ParentDev != dev.Tid {
		t.Fatalf("review = %+v, want a review task naming %s", review, dev.Tid)
	}
	if len(review.Checks) != 1 || review.Checks[0] != dev.Checks[0] {
		t.Fatalf("review checks = %v, want the development task's %v", review.Checks, dev.Checks)
	}
	if review.Tid == dev.Tid {
		t.Fatal("the review reused the development task's identity")
	}

	// A review may not pick its own checks: two check sets would drift.
	if _, err := coord.Add(s, coord.AddInput{
		Project: "p", Goal: "review", ReviewOf: dev.Tid, Checks: []string{"something else"},
	}); err == nil {
		t.Fatal("a review task was allowed to declare its own checks")
	}
	// A review of a review is a category error.
	if _, err := coord.Add(s, coord.AddInput{Project: "p", Goal: "review again", ReviewOf: review.Tid}); err == nil {
		t.Fatal("a review of a review task was accepted")
	}
	// A review of a task in another project does not exist.
	if _, err := coord.Add(s, coord.AddInput{Project: "other", Goal: "review", ReviewOf: dev.Tid}); err == nil {
		t.Fatal("a review was created for a task in another project")
	}
}

// TestAddRefusesASecondOpenReview is P0-2's acceptance test: two open reviews of
// one development task are two dispatch targets for one verdict. The second add is
// refused and names the open review; once that review records a verdict, a new one
// is accepted.
func TestAddRefusesASecondOpenReview(t *testing.T) {
	s, _ := open(t)
	dev := add(t, s, "p")
	review := addReview(t, s, "p", dev.Tid)

	_, err := coord.Add(s, coord.AddInput{Project: "p", Goal: "review " + dev.Tid, ReviewOf: dev.Tid})
	if err == nil {
		t.Fatal("a second open review was added for one development task")
	}
	for _, want := range []string{dev.Tid, review.Tid, "no verdict"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("refusal %q does not name %q", err, want)
		}
	}

	// A reviewer's verdict ends the wait: the first review has done its job, and a
	// re-review after a fail may have its own task.
	claim(t, s, "p", "s-rev", review.Tid)
	report(t, s, coord.ReportInput{Project: "p", Session: "s-rev", Task: review.Tid, Role: "review",
		State: "fail", Note: "the parser misses empty input"})
	again, err := coord.Add(s, coord.AddInput{Project: "p", Goal: "review " + dev.Tid, ReviewOf: dev.Tid})
	if err != nil {
		t.Fatalf("a review after a verdict was refused: %v", err)
	}
	if again.ParentDev != dev.Tid || again.Kind != coord.KindReview {
		t.Fatalf("review = %+v, want a review of %s", again, dev.Tid)
	}
}

// TestAddRefusesAReviewOfClosedWork: a completed task is never reopened, so new
// work is a new task even when the same goal comes round again.
func TestAddRefusesAReviewOfClosedWork(t *testing.T) {
	s, _ := open(t)
	dev := add(t, s, "p")
	review := addReview(t, s, "p", dev.Tid)
	if _, err := coord.Claim(s, coord.ClaimInput{Project: "p", Session: "s-dev", Task: dev.Tid}); err != nil {
		t.Fatal(err)
	}
	devDone(t, s, "p", "s-dev", dev.Tid)
	claim(t, s, "p", "s-rev", review.Tid)
	runCheck(t, s, "p", "s-rev", review.Tid, dev.Checks[0], 0)
	slotPass(t, s, "p", "s-rev", review.Tid, fixtureDigest)
	if _, err := coord.Done(s, coord.DoneInput{Project: "p", Session: "s-rev", Task: review.Tid}); err != nil {
		t.Fatalf("done: %v", err)
	}
	if _, err := coord.Add(s, coord.AddInput{Project: "p", Goal: "again", ReviewOf: dev.Tid}); err == nil {
		t.Fatal("a closed development task accepted a new review; a completed task is never reopened")
	}
}

// lockedDoc writes a document carrying the marker the specs regime writes at the
// top of every locked page, and returns its absolute path.
func lockedDoc(t *testing.T, body string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "spec.md")
	doc := "<!-- specs:locked:abc1234 2026-11-25 type=spec -->\n\n# Spec\n\n" + body + "\n"
	if err := os.WriteFile(p, []byte(doc), 0o644); err != nil {
		t.Fatalf("write document: %v", err)
	}
	return p
}

// TestAddRecordsTheLockedDocumentAndItsCriteria: a task carries the standard it
// implements — the document and the criteria — in its own row, so a reviewer reads
// what the work was commissioned against rather than asking the developer.
func TestAddRecordsTheLockedDocumentAndItsCriteria(t *testing.T) {
	s, _ := open(t)
	doc := lockedDoc(t, "the rules")
	task, err := coord.Add(s, coord.AddInput{
		Project: "p", Goal: "g", Checks: []string{"true"},
		Spec: doc, AC: []string{"AC1", "AC2"},
	})
	if err != nil {
		t.Fatalf("add: %v", err)
	}
	if task.Spec != doc {
		t.Fatalf("spec = %q, want %q", task.Spec, doc)
	}
	if len(task.AC) != 2 || task.AC[0] != "AC1" {
		t.Fatalf("ac = %v, want AC1 and AC2", task.AC)
	}
	// The row, not just the value handed back: the standard survives the read.
	for _, r := range rows(t, s, "p") {
		if r.Kind != memory.KindTask {
			continue
		}
		var ex struct {
			Spec string   `json:"spec"`
			AC   []string `json:"ac"`
		}
		if err := json.Unmarshal([]byte(r.Extra), &ex); err != nil {
			t.Fatalf("row extra: %v", err)
		}
		if ex.Spec != doc || len(ex.AC) != 2 {
			t.Fatalf("row carries spec=%q ac=%v, want the document and both criteria", ex.Spec, ex.AC)
		}
	}
}

// TestAddRecordsTheReasonForNoDocument: a change no document governs is a fact
// worth recording, so it is written down instead of left blank.
func TestAddRecordsTheReasonForNoDocument(t *testing.T) {
	s, _ := open(t)
	task, err := coord.Add(s, coord.AddInput{
		Project: "p", Goal: "g", Checks: []string{"true"},
		NoSpec: "a one-line typo fix; no document governs it",
	})
	if err != nil {
		t.Fatalf("add: %v", err)
	}
	if task.Spec != "" || task.NoSpecReason == "" {
		t.Fatalf("task = %+v, want the reason and no document", task)
	}
}

// TestAddRefusesADocumentItCannotVouchFor: fs records a standard only when the
// document is one it can vouch for at write time — absolute, present, and carrying
// the marker that says someone signed it.
func TestAddRefusesADocumentItCannotVouchFor(t *testing.T) {
	s, _ := open(t)
	unlocked := filepath.Join(t.TempDir(), "draft.md")
	if err := os.WriteFile(unlocked, []byte("# draft\n\nnothing signed here\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	prose := filepath.Join(t.TempDir(), "prose.md")
	if err := os.WriteFile(prose, []byte("# notes\n\nThe lock line is <!-- specs:locked:abc1234 2026-11-25 type=spec --> and that is all.\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ name, spec string }{
		{"relative", "docs/spec.md"},
		{"missing", filepath.Join(t.TempDir(), "gone.md")},
		{"unlocked", unlocked},
		{"a mention in prose", prose},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := coord.Add(s, coord.AddInput{Project: "p", Goal: "g", Checks: []string{"true"}, Spec: tc.spec})
			if err == nil {
				t.Fatalf("accepted a %s document; fs records only a locked one", tc.name)
			}
			if countKind(rows(t, s, "p"), memory.KindTask) != 0 {
				t.Fatal("the refusal wrote a row")
			}
		})
	}
}

// TestAddRefusesAStandardAndAReason: a task names the document or the reason it has
// none, never both — the two answers contradict each other.
func TestAddRefusesAStandardAndAReason(t *testing.T) {
	s, _ := open(t)
	doc := lockedDoc(t, "the rules")
	_, err := coord.Add(s, coord.AddInput{
		Project: "p", Goal: "g", Checks: []string{"true"},
		Spec: doc, NoSpec: "no document governs this",
	})
	if err == nil {
		t.Fatal("accepted a document and a reason at once")
	}
}

// TestAddRefusesNeitherAStandardNorAReason is AC1: a task that names no standard
// and does not say why is refused, because nothing would tell the reviewer what
// "done" means.
func TestAddRefusesNeitherAStandardNorAReason(t *testing.T) {
	s, _ := open(t)
	_, err := coord.Add(s, coord.AddInput{Project: "p", Goal: "g", Checks: []string{"true"}})
	if err == nil {
		t.Fatal("accepted a task with no standard and no reason")
	}
	if countKind(rows(t, s, "p"), memory.KindTask) != 0 {
		t.Fatal("the refusal wrote a row")
	}
}

// TestAddRefusesCriteriaWithoutADocument: criteria are criteria of a document, so a
// task that records none cannot name any.
func TestAddRefusesCriteriaWithoutADocument(t *testing.T) {
	s, _ := open(t)
	_, err := coord.Add(s, coord.AddInput{
		Project: "p", Goal: "g", Checks: []string{"true"},
		NoSpec: "no document governs this", AC: []string{"AC1"},
	})
	if err == nil {
		t.Fatal("accepted criteria for a task with no document")
	}
}

// TestAReviewInheritsTheStandard: the reviewer checks the standard the work was
// commissioned against, so the review carries the development task's document and
// criteria whether or not anyone remembers to pass them again.
func TestAReviewInheritsTheStandard(t *testing.T) {
	s, _ := open(t)
	doc := lockedDoc(t, "the rules")
	dev, err := coord.Add(s, coord.AddInput{
		Project: "p", Goal: "g", Checks: []string{"true"}, Spec: doc, AC: []string{"AC1"},
	})
	if err != nil {
		t.Fatalf("add dev: %v", err)
	}
	review, err := coord.Add(s, coord.AddInput{Project: "p", Goal: "review", ReviewOf: dev.Tid})
	if err != nil {
		t.Fatalf("add review: %v", err)
	}
	if review.Spec != doc || len(review.AC) != 1 || review.AC[0] != "AC1" {
		t.Fatalf("review standard = %q/%v, want the development task's", review.Spec, review.AC)
	}
}

// TestAReviewNamesNoStandardOfItsOwn: a review that names its own document would
// let a reviewer choose the standard it is judged by.
func TestAReviewNamesNoStandardOfItsOwn(t *testing.T) {
	s, _ := open(t)
	dev := add(t, s, "p")
	doc := lockedDoc(t, "the rules")
	for _, in := range []coord.AddInput{
		{Project: "p", Goal: "r", ReviewOf: dev.Tid, Spec: doc},
		{Project: "p", Goal: "r", ReviewOf: dev.Tid, NoSpec: "no document governs this"},
		{Project: "p", Goal: "r", ReviewOf: dev.Tid, AC: []string{"AC1"}},
	} {
		if _, err := coord.Add(s, in); err == nil {
			t.Fatalf("a review accepted a standard of its own: %+v", in)
		}
	}
}
