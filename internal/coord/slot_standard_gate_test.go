package coord

import (
	"strings"
	"testing"
	"time"
)

// TestSlotsAtAsksTheTaskWhetherNoneMayAnswer covers the gate's half of the rule.
// The write path refuses both mismatches, so these rows can only come from a build
// that did not check — which is exactly why the gate asks the task and not the row.
func TestSlotsAtAsksTheTaskWhetherNoneMayAnswer(t *testing.T) {
	digest := "abc1234"
	at := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	answer := func(slot, state, note string) Evidence {
		return Evidence{Session: "s-rev", Role: "review", Slot: slot, State: state, Digest: digest, Note: note, At: &at}
	}
	governed := Task{Tid: "t-rev", Kind: KindReview, Spec: "/tmp/spec.md"}
	bare := Task{Tid: "t-rev", Kind: KindReview, NoSpecReason: "no document governs this"}
	legacy := Task{Tid: "t-rev", Kind: KindReview}

	cases := []struct {
		name  string
		task  Task
		rows  []Evidence
		want  string // the missing answer the gate names, or "" for clean
		check func(t *testing.T, passed []SlotResult)
	}{
		{
			name: "none cannot answer a governed task",
			task: governed,
			rows: []Evidence{answer("spec", stateNone, "nothing governs"), answer("tests", "pass", ""), answer("regression", "pass", "")},
			want: "spec (recorded --none",
		},
		{
			name: "a verdict cannot answer a task that recorded none",
			task: bare,
			rows: []Evidence{answer("spec", "pass", ""), answer("tests", "pass", ""), answer("regression", "pass", "")},
			want: "spec (recorded pass",
		},
		{
			name: "none answers a task that recorded none",
			task: bare,
			rows: []Evidence{answer("spec", stateNone, "no document governs this"), answer("tests", "pass", ""), answer("regression", "pass", "")},
			check: func(t *testing.T, passed []SlotResult) {
				if len(passed) != 3 || passed[0].Verdict != stateNone {
					t.Fatalf("passed = %+v, want the gap recorded as an answer", passed)
				}
			},
		},
		{
			name: "a governed task is answered by its own commands",
			task: governed,
			rows: []Evidence{answer("spec", "pass", ""), answer("tests", "pass", ""), answer("regression", "pass", "")},
			check: func(t *testing.T, passed []SlotResult) {
				if len(passed) != 3 || passed[0].Verdict != "pass" {
					t.Fatalf("passed = %+v, want the document judged by a verdict", passed)
				}
			},
		},
		{
			name: "a task written before the standard existed accepts either answer",
			task: legacy,
			rows: []Evidence{answer("spec", stateNone, "nothing governs"), answer("tests", "pass", ""), answer("regression", "pass", "")},
			check: func(t *testing.T, passed []SlotResult) {
				if len(passed) != 3 {
					t.Fatalf("passed = %+v, want three answers", passed)
				}
			},
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			passed, missing, failed := slotsAt(c.rows, "s-rev", digest, c.task)
			if len(failed) != 0 {
				t.Fatalf("failed = %v, want none", failed)
			}
			if c.want != "" {
				if len(missing) != 1 || !strings.Contains(missing[0], c.want) {
					t.Fatalf("missing = %v, want one answer missing: %s", missing, c.want)
				}
				return
			}
			if len(missing) != 0 {
				t.Fatalf("missing = %v, want none", missing)
			}
			c.check(t, passed)
		})
	}
}
