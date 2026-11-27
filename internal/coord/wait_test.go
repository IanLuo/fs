package coord_test

import (
	"strings"
	"testing"
	"time"

	"github.com/flagship-dev/flagship/internal/coord"
	"github.com/flagship-dev/flagship/internal/memory"
)

// sessionFromPrompt reads the identity fs minted for the agent out of the prompt.
// It is how the fake agent knows what to claim as.
func sessionFromPrompt(t *testing.T, prompt string) string {
	t.Helper()
	fields := strings.Fields(prompt)
	for i, f := range fields {
		if f == "session" && i+1 < len(fields) {
			return strings.TrimSuffix(fields[i+1], ".")
		}
	}
	t.Fatalf("prompt names no session:\n%s", prompt)
	return ""
}

// TestDispatchWaitsForTheAgentToClaim: a started pane is not evidence that the
// agent took the prompt. The dispatch succeeds because a row says the agent
// claimed, and the pane is left alone.
func TestDispatchWaitsForTheAgentToClaim(t *testing.T) {
	s, _ := open(t)
	task := add(t, s, "p")
	fake := &fakeLauncher{}
	fake.onStart = func(_ coord.LaunchSpec, prompt string) {
		sid := sessionFromPrompt(t, prompt)
		if _, err := coord.Claim(s, coord.ClaimInput{Project: "p", Session: sid, Task: task.Tid}); err != nil {
			t.Fatalf("agent claim: %v", err)
		}
	}

	_, err := coord.Dispatch(s, coord.DispatchInput{
		Project: "p", Task: task.Tid, Dir: t.TempDir(), Wait: 2 * time.Second,
	}, fake)
	if err != nil {
		t.Fatalf("dispatch: %v", err)
	}
	if len(fake.started) != 1 {
		t.Fatalf("started %d agents, want 1", len(fake.started))
	}
	if n := len(launchRows(t, s, "p")); n != 1 {
		t.Errorf("%d launch rows, want 1", n)
	}
	if len(fake.closed) != 0 {
		t.Errorf("dispatch closed a pane it should have left open: %v", fake.closed)
	}
}

// TestDispatchAcceptsEvidenceWithoutAClaim: the agent may write a signal before
// it claims. Any evidence from the dispatched session is proof it woke.
func TestDispatchAcceptsEvidenceWithoutAClaim(t *testing.T) {
	s, _ := open(t)
	task := add(t, s, "p")
	fake := &fakeLauncher{}
	fake.onStart = func(_ coord.LaunchSpec, prompt string) {
		sid := sessionFromPrompt(t, prompt)
		if err := s.PutEvent(memory.Scope("p"), task.Tid, sid, 1, "progress", `{"state":"progress","role":"dev"}`); err != nil {
			t.Fatalf("agent evidence: %v", err)
		}
	}

	_, err := coord.Dispatch(s, coord.DispatchInput{
		Project: "p", Task: task.Tid, Dir: t.TempDir(), Wait: 2 * time.Second,
	}, fake)
	if err != nil {
		t.Fatalf("dispatch: %v", err)
	}
}

// TestDispatchRefusesAnAgentThatNeverWakes: nothing claimed and nothing written
// inside the window is a refusal. The pane stays open because a slow start must not
// be killed, one line names the pane and the session, and the launch row is there
// either way — it is written before the agent is told anything.
func TestDispatchRefusesAnAgentThatNeverWakes(t *testing.T) {
	s, _ := open(t)
	task := add(t, s, "p")
	fake := &fakeLauncher{}

	_, err := coord.Dispatch(s, coord.DispatchInput{
		Project: "p", Task: task.Tid, Dir: t.TempDir(), Wait: 20 * time.Millisecond,
	}, fake)
	if err == nil {
		t.Fatal("an agent that never woke was reported as started")
	}
	if strings.Contains(err.Error(), "\n") {
		t.Errorf("refusal is more than one line: %q", err)
	}
	if !strings.Contains(err.Error(), "pane-fs-") || !strings.Contains(err.Error(), "session d-") {
		t.Errorf("refusal does not name the pane and the session: %v", err)
	}
	if n := len(launchRows(t, s, "p")); n != 1 {
		t.Errorf("%d launch rows after a declined window, want 1: the record is written before the prompt, so it exists whichever way the window went", n)
	}
	if len(fake.closed) != 0 {
		t.Errorf("dispatch closed the slow pane: %v", fake.closed)
	}
	if len(fake.status) != 1 {
		t.Errorf("the pane is not still open: %v", fake.status)
	}
}

// TestDispatchReturnsWithoutAWindow: dispatch does not wait unless the caller asks
// for a window. A launch nobody watched says only that fs started a pane: whether
// the agent woke is asked of the launcher, and status is where that is answered.
func TestDispatchReturnsWithoutAWindow(t *testing.T) {
	s, _ := open(t)
	task := add(t, s, "p")
	fake := &fakeLauncher{}

	started := time.Now()
	_, err := coord.Dispatch(s, coord.DispatchInput{
		Project: "p", Task: task.Tid, Dir: t.TempDir(),
	}, fake)
	if err != nil {
		t.Fatalf("dispatch: %v", err)
	}
	if elapsed := time.Since(started); elapsed > time.Second {
		t.Errorf("dispatch without a window took %s", elapsed)
	}
	if n := len(launchRows(t, s, "p")); n != 1 {
		t.Errorf("%d launch rows, want 1", n)
	}
}

// TestDispatchAllowsRedispatchOnceThePaneIsGone: the no-retry rule is about a
// launcher that fails, not an agent that never woke. The launcher says the pane is
// gone, so the second dispatch is the recovery, and it names the attempt it ends.
func TestDispatchAllowsRedispatchOnceThePaneIsGone(t *testing.T) {
	s, now := open(t)
	task := add(t, s, "p")
	fake := &fakeLauncher{}

	_, err := coord.Dispatch(s, coord.DispatchInput{
		Project: "p", Task: task.Tid, Dir: t.TempDir(), Wait: 20 * time.Millisecond,
	}, fake)
	if err == nil {
		t.Fatal("the first agent never woke but dispatch succeeded")
	}
	if len(fake.started) != 1 {
		t.Fatalf("started %d agents, want 1", len(fake.started))
	}

	// The attempt is over: reap closed the pane nobody saw wake. That is the signal
	// a re-dispatch goes on — a pane that is still there is still a worker, whatever
	// its lease says.
	for pane := range fake.status {
		delete(fake.status, pane)
	}
	*now = now.Add(time.Second) // a re-dispatch happens in a later second
	fake.onStart = func(_ coord.LaunchSpec, prompt string) {
		sid := sessionFromPrompt(t, prompt)
		if _, err := coord.Claim(s, coord.ClaimInput{Project: "p", Session: sid, Task: task.Tid}); err != nil {
			t.Fatalf("second agent claim: %v", err)
		}
	}
	second, err := coord.Dispatch(s, coord.DispatchInput{
		Project: "p", Task: task.Tid, Dir: t.TempDir(), Wait: 2 * time.Second,
	}, fake)
	if err != nil {
		t.Fatalf("re-dispatch after the pane went away: %v", err)
	}
	if second.Previous == nil {
		t.Fatal("the re-dispatch did not name the earlier attempt")
	}
	if !strings.Contains(second.Previous.Session, "d-") || second.Previous.Pane == "" {
		t.Errorf("previous attempt = %+v, want the session and pane", second.Previous)
	}
	if want := "pane-" + fake.started[0].Name; second.Previous.Pane != want {
		t.Errorf("previous pane = %q, want %q", second.Previous.Pane, want)
	}
	if second.Session == second.Previous.Session {
		t.Errorf("re-dispatch reused session %s", second.Session)
	}
}
