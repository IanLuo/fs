package coord_test

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/flagship-dev/flagship/internal/coord"
	"github.com/flagship-dev/flagship/internal/memory"
)

// TestPrefRecordsTheOrder: the list is the preference, so its order is the fact. A
// reader asking which agent a role tries first is asking which row came first in
// the list, not which name sorts first.
func TestPrefRecordsTheOrder(t *testing.T) {
	s, _ := open(t)
	if _, err := coord.SetPref(s, coord.PrefInput{Project: "p", Role: "dev", Agents: []string{"claude", "opencode", "pi"}}); err != nil {
		t.Fatalf("pref: %v", err)
	}
	task := add(t, s, "p")
	if _, err := coord.SetPath(s, coord.PathInput{Project: "p", Path: t.TempDir()}); err != nil {
		t.Fatalf("path: %v", err)
	}
	got := step(t, plan(t, s, coord.StatusInput{}), task.Tid)
	if got.State != coord.PlanUnowned {
		t.Fatalf("state = %q (%s), want %q", got.State, got.Reason, coord.PlanUnowned)
	}
	if !strings.Contains(got.Command, "--kind claude") {
		t.Fatalf("command = %q, want the first listed kind", got.Command)
	}
}

// TestPrefNewestRowWins: a preference that changed is a new row, and the newest row
// is the whole list. A merge of two lists would be a preference nobody wrote.
func TestPrefNewestRowWins(t *testing.T) {
	s, now := open(t)
	if _, err := coord.SetPref(s, coord.PrefInput{Project: "p", Role: "dev", Agents: []string{"claude", "pi"}}); err != nil {
		t.Fatalf("pref: %v", err)
	}
	*now = now.Add(time.Minute)
	if _, err := coord.SetPref(s, coord.PrefInput{Project: "p", Role: "dev", Agents: []string{"pi"}}); err != nil {
		t.Fatalf("pref: %v", err)
	}

	task := add(t, s, "p")
	if _, err := coord.SetPath(s, coord.PathInput{Project: "p", Path: t.TempDir()}); err != nil {
		t.Fatalf("path: %v", err)
	}
	got := step(t, plan(t, s, coord.StatusInput{}), task.Tid)
	if got.State != coord.PlanUnowned {
		t.Fatalf("state = %q (%s), want %q", got.State, got.Reason, coord.PlanUnowned)
	}
	if !strings.Contains(got.Command, "--kind pi") || strings.Contains(got.Command, "claude") {
		t.Fatalf("command = %q, want the newest list alone", got.Command)
	}
}

// TestPrefIsPerRole: dev and review are two lists. A project that develops with one
// agent and reviews with another is the case the split exists for.
func TestPrefIsPerRole(t *testing.T) {
	s, _ := open(t)
	if _, err := coord.SetPref(s, coord.PrefInput{Project: "p", Role: "dev", Agents: []string{"claude"}}); err != nil {
		t.Fatalf("pref dev: %v", err)
	}
	if _, err := coord.SetPref(s, coord.PrefInput{Project: "p", Role: "review", Agents: []string{"pi"}}); err != nil {
		t.Fatalf("pref review: %v", err)
	}
	task := add(t, s, "p")
	review := addReview(t, s, "p", task.Tid)
	claim(t, s, "p", "s-dev", task.Tid)
	devDone(t, s, "p", "s-dev", task.Tid)

	step := step(t, plan(t, s, coord.StatusInput{Launcher: &fakeLauncher{}}), review.Tid)
	if step.State != coord.PlanReviewReady {
		t.Fatalf("state = %q, want %q", step.State, coord.PlanReviewReady)
	}
	if !strings.Contains(step.Command, "--worktree --kind pi") {
		t.Fatalf("command = %q, want the review's own list", step.Command)
	}
}

// TestPrefRefusesWhatItCannotRead: a role nobody reads, a list with no agents, and a
// list that repeats itself are refused before a row is written.
func TestPrefRefusesWhatItCannotRead(t *testing.T) {
	s, _ := open(t)
	for _, in := range []coord.PrefInput{
		{Project: "p", Role: "qa", Agents: []string{"pi"}},
		{Project: "p", Role: "dev"},
		{Project: "p", Role: "dev", Agents: []string{"pi", "pi"}},
		{Project: "p", Role: "dev", Agents: []string{"  "}},
	} {
		if _, err := coord.SetPref(s, in); err == nil {
			t.Errorf("pref %+v: accepted, want a refusal", in)
		}
	}
}

// TestDispatchUsesTheProjectsPreference: the recorded list decides which agent runs,
// without the caller repeating a flag the project already answered.
func TestDispatchUsesTheProjectsPreference(t *testing.T) {
	s, _ := open(t)
	task := add(t, s, "p")
	if _, err := coord.SetPath(s, coord.PathInput{Project: "p", Path: t.TempDir()}); err != nil {
		t.Fatalf("path: %v", err)
	}
	if _, err := coord.SetPref(s, coord.PrefInput{Project: "p", Role: "dev", Agents: []string{"claude", "pi"}}); err != nil {
		t.Fatalf("pref: %v", err)
	}

	l := &fakeLauncher{}
	if _, err := coord.Dispatch(s, coord.DispatchInput{Project: "p", Task: task.Tid}, l); err != nil {
		t.Fatalf("dispatch: %v", err)
	}
	if len(l.started) != 1 || l.started[0].Kind != "claude" {
		t.Fatalf("started = %+v, want the first listed kind", l.started)
	}
}

// TestDispatchTakesTheFlagOverThePreference: a caller naming an agent is asking for
// that agent, not voting on the project's list.
func TestDispatchTakesTheFlagOverThePreference(t *testing.T) {
	s, _ := open(t)
	task := add(t, s, "p")
	if _, err := coord.SetPath(s, coord.PathInput{Project: "p", Path: t.TempDir()}); err != nil {
		t.Fatalf("path: %v", err)
	}
	if _, err := coord.SetPref(s, coord.PrefInput{Project: "p", Role: "dev", Agents: []string{"claude"}}); err != nil {
		t.Fatalf("pref: %v", err)
	}

	l := &fakeLauncher{}
	if _, err := coord.Dispatch(s, coord.DispatchInput{Project: "p", Task: task.Tid, Kind: "codex"}, l); err != nil {
		t.Fatalf("dispatch: %v", err)
	}
	if len(l.started) != 1 || l.started[0].Kind != "codex" {
		t.Fatalf("started = %+v, want the flag's kind", l.started)
	}
}

// dispatchFails is one dispatch against a launcher that cannot start anything.
func dispatchFails(t *testing.T, s *memory.Store, task, project string) error {
	t.Helper()
	_, err := coord.Dispatch(s, coord.DispatchInput{Project: project, Task: task},
		&fakeLauncher{startErr: errors.New("herdr: unknown agent kind")})
	return err
}

// TestALaunchFailureIsRecordedAndTheNextKindIsNamed: the failure is a row, and the
// very refusal that reports it names the next kind — a fallback the reader can see,
// not one this call performs behind their back.
func TestALaunchFailureIsRecordedAndTheNextKindIsNamed(t *testing.T) {
	s, _ := open(t)
	task := add(t, s, "p")
	if _, err := coord.SetPath(s, coord.PathInput{Project: "p", Path: t.TempDir()}); err != nil {
		t.Fatalf("path: %v", err)
	}
	if _, err := coord.SetPref(s, coord.PrefInput{Project: "p", Role: "dev", Agents: []string{"claude", "opencode", "pi"}}); err != nil {
		t.Fatalf("pref: %v", err)
	}

	err := dispatchFails(t, s, task.Tid, "p")
	if err == nil {
		t.Fatal("dispatch succeeded, want the launcher's refusal")
	}
	if !strings.Contains(err.Error(), "the next kind to try is opencode") {
		t.Fatalf("error = %v, want the next kind named", err)
	}

	got := step(t, plan(t, s, coord.StatusInput{}), task.Tid)
	if got.State != coord.PlanUnowned {
		t.Fatalf("state = %q, want %q", got.State, coord.PlanUnowned)
	}
	if !strings.Contains(got.Command, "--kind opencode") {
		t.Fatalf("command = %q, want the kind after the failure", got.Command)
	}
}

// TestPlanSaysWhenEveryListedKindFailed: when the list is spent, the step is a fact
// about the launcher, not a fourth dispatch of the same failure.
func TestPlanSaysWhenEveryListedKindFailed(t *testing.T) {
	s, _ := open(t)
	task := add(t, s, "p")
	if _, err := coord.SetPath(s, coord.PathInput{Project: "p", Path: t.TempDir()}); err != nil {
		t.Fatalf("path: %v", err)
	}
	if _, err := coord.SetPref(s, coord.PrefInput{Project: "p", Role: "dev", Agents: []string{"claude", "opencode"}}); err != nil {
		t.Fatalf("pref: %v", err)
	}
	for i := 0; i < 2; i++ {
		if err := dispatchFails(t, s, task.Tid, "p"); err == nil {
			t.Fatalf("dispatch %d succeeded, want a refusal", i+1)
		}
	}

	got := step(t, plan(t, s, coord.StatusInput{}), task.Tid)
	if got.State != coord.PlanKindFailed {
		t.Fatalf("state = %q (%s), want %q", got.State, got.Reason, coord.PlanKindFailed)
	}
	if got.Command != "" {
		t.Fatalf("command = %q, want none: nothing fs knows how to start", got.Command)
	}

	// A fourth dispatch is refused rather than repeating a failure the rows already
	// record, and the refusal says how to answer it.
	err := dispatchFails(t, s, task.Tid, "p")
	if err == nil || !strings.Contains(err.Error(), "every agent kind dev work lists") {
		t.Fatalf("error = %v, want the spent list named", err)
	}
}

// TestAFlagStillStartsAKindTheListGaveUpOn: an explicit --kind is a reader asking for
// that agent, so it is not filtered by the project's ladder.
func TestAFlagStillStartsAKindTheListGaveUpOn(t *testing.T) {
	s, _ := open(t)
	task := add(t, s, "p")
	if _, err := coord.SetPath(s, coord.PathInput{Project: "p", Path: t.TempDir()}); err != nil {
		t.Fatalf("path: %v", err)
	}
	if _, err := coord.SetPref(s, coord.PrefInput{Project: "p", Role: "dev", Agents: []string{"claude"}}); err != nil {
		t.Fatalf("pref: %v", err)
	}
	if err := dispatchFails(t, s, task.Tid, "p"); err == nil {
		t.Fatal("dispatch succeeded, want a refusal")
	}

	l := &fakeLauncher{}
	if _, err := coord.Dispatch(s, coord.DispatchInput{Project: "p", Task: task.Tid, Kind: "codex"}, l); err != nil {
		t.Fatalf("dispatch --kind codex: %v", err)
	}
	if len(l.started) != 1 || l.started[0].Kind != "codex" {
		t.Fatalf("started = %+v, want the named kind", l.started)
	}
}
