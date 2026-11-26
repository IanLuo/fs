package coord_test

import (
	"strings"
	"testing"

	"github.com/flagship-dev/flagship/internal/coord"
	"github.com/flagship-dev/flagship/internal/memory"
)

// reviewWithStandard returns an open review task and the session that holds it,
// for a development task written against the standard the caller names: a locked
// document, or the reason none governs the change.
func reviewWithStandard(t *testing.T, spec, noSpec string) (*memory.Store, coord.ReportInput) {
	t.Helper()
	s, _ := open(t)
	in := coord.AddInput{Project: "p", Goal: "g", Checks: []string{"true"}}
	if spec != "" {
		in.Spec, in.AC = spec, []string{"AC1: x"}
	} else {
		in.NoSpec = noSpec
	}
	dev, err := coord.Add(s, in)
	if err != nil {
		t.Fatalf("add: %v", err)
	}
	claim(t, s, "p", "s-dev", dev.Tid)
	review := addReview(t, s, "p", dev.Tid)
	claim(t, s, "p", "s-rev", review.Tid)
	return s, coord.ReportInput{Project: "p", Session: "s-rev", Task: review.Tid, Role: "review"}
}

// TestNoneIsRefusedWhenADocumentGovernsTheChange: the standard is a fact the task
// carries, so a reviewer cannot answer the spec question away with --none. Without
// this, a task commissioned against a document closes having never been judged
// against it, and the gate calls that passed.
func TestNoneIsRefusedWhenADocumentGovernsTheChange(t *testing.T) {
	s, in := reviewWithStandard(t, lockedDoc(t, "rules"), "")
	in.Slot, in.None, in.Digest = "spec", "no document governs this", "abc1234"

	if _, err := coord.Report(s, in); err == nil {
		t.Fatal("--none was accepted on a task that names a locked document")
	} else if !strings.Contains(err.Error(), "locked document") {
		t.Fatalf("refusal = %v, want it to name the document", err)
	}
}

// TestSpecVerdictIsRefusedWhenTheTaskRecordedNoDocument: the gap the task recorded
// is the answer, so a verdict on the spec question is not one. Without this, a
// reviewer invents the standard the task said it had none of.
func TestSpecVerdictIsRefusedWhenTheTaskRecordedNoDocument(t *testing.T) {
	s, in := reviewWithStandard(t, "", noSpecFixture)
	in.Slot, in.State, in.Command, in.Exit, in.Digest = "spec", "pass", "true", exit(0), "abc1234"

	_, err := coord.Report(s, in)
	if err == nil || !strings.Contains(err.Error(), "records no governing document") {
		t.Fatalf("spec pass on a --none task = %v, want a refusal naming the recorded reason", err)
	}
}
