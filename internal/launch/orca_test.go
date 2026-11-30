package launch

import (
	"errors"
	"strings"
	"testing"

	"github.com/flagship-dev/flagship/internal/coord"
)

// TestOrcaStartLaunchesATerminalWithoutThePrompt: fs writes its launch row
// between Start and Prompt, so Start must not carry the work order. --surface
// terminal is required because fs lists and closes by terminal handle.
func TestOrcaStartLaunchesATerminalWithoutThePrompt(t *testing.T) {
	calls := stub(t, map[string]string{
		"agent launch": `{"ok":true,"result":{"outcome":{"kind":"terminal","handle":"term_9"}}}`,
	}, nil)

	h, err := Orca{}.Start(coord.LaunchSpec{Name: "fs-abc", Kind: "omp", Dir: "/tmp/x"})
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	if h.Pane != "term_9" || h.Name != "fs-abc" || h.Dir != "/tmp/x" {
		t.Errorf("handle = %+v, want the terminal, name and directory", h)
	}
	if len(*calls) != 1 {
		t.Fatalf("made %d calls, want 1", len(*calls))
	}
	got := strings.Join((*calls)[0], " ")
	for _, want := range []string{"agent launch", "--agent omp", "--worktree path:/tmp/x", "--surface terminal", "--json"} {
		if !strings.Contains(got, want) {
			t.Errorf("start = %q, want %q", got, want)
		}
	}
	if strings.Contains(got, "--prompt") {
		t.Errorf("start = %q, want no prompt before the launch row", got)
	}
}

// TestOrcaStartRefusesAChat: a chat has no terminal handle, so fs could never
// list or close it.
func TestOrcaStartRefusesAChat(t *testing.T) {
	stub(t, map[string]string{
		"agent launch": `{"ok":true,"result":{"outcome":{"kind":"structured","handle":"orca_session_id:abc"}}}`,
	}, nil)

	_, err := Orca{}.Start(coord.LaunchSpec{Name: "fs-abc", Kind: "omp", Dir: "/tmp/x"})
	if err == nil || !strings.Contains(err.Error(), "not a terminal") {
		t.Fatalf("start = %v, want a refusal naming the surface", err)
	}
}

// TestOrcaPromptUsesMail: Orca refuses terminal send to an agent. The work order
// goes to the terminal's mailbox, where the agent reads it.
func TestOrcaPromptUsesMail(t *testing.T) {
	calls := stub(t, map[string]string{
		"orchestration send": `{"ok":true,"result":{"messageId":"msg_1"}}`,
	}, nil)

	if err := (Orca{}).Prompt(coord.Handle{Pane: "term_9", Name: "fs-abc"}, "do the work"); err != nil {
		t.Fatalf("prompt: %v", err)
	}
	if len(*calls) != 1 {
		t.Fatalf("made %d calls, want 1", len(*calls))
	}
	got := strings.Join((*calls)[0], " ")
	for _, want := range []string{"orchestration send", "--to term_9", "--type dispatch", "--subject fs-abc", "--body do the work"} {
		if !strings.Contains(got, want) {
			t.Errorf("prompt = %q, want %q", got, want)
		}
	}
	if strings.Contains(got, "terminal send") {
		t.Errorf("prompt = %q, want mail, not terminal input", got)
	}
}

// TestOrcaListJoinsTerminalsAndAgents: a terminal with no agent yet is a live
// idle pane; a terminal agent is working only when Orca says working.
func TestOrcaListJoinsTerminalsAndAgents(t *testing.T) {
	stub(t, map[string]string{
		"worktree ps": `{"ok":true,"result":{"worktrees":[
			{"agents":[
				{"address":"term_a","state":"working"},
				{"paneKey":"t2:l2","state":"done"},
				{"orcaSessionId":"chat-1","address":"orca_session_id:chat-1","state":"working"}]}]}}`,
		"terminal list": `{"ok":true,"result":{"terminals":[
			{"handle":"term_a","tabId":"t1","leafId":"l1"},
			{"handle":"term_b","tabId":"t2","leafId":"l2"},
			{"handle":"term_c","tabId":"t3","leafId":"l3"}]}}`,
	}, nil)

	got, err := Orca{}.List()
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if got["term_a"] != coord.StatusWorking {
		t.Errorf("term_a = %q, want working", got["term_a"])
	}
	for _, handle := range []string{"term_b", "term_c"} {
		if got[handle] != coord.StatusIdle {
			t.Errorf("%s = %q, want idle", handle, got[handle])
		}
	}
	if _, ok := got["chat-1"]; ok {
		t.Error("a chat session is not a terminal handle")
	}
}

// TestOrcaCloseToleratesAStaleHandle: closing twice is not an error.
func TestOrcaCloseToleratesAStaleHandle(t *testing.T) {
	stub(t, nil, map[string]error{
		"terminal close --terminal term_9 --json": errors.New(`exit status 1: {"ok":false,"error":{"code":"terminal_handle_stale"}}`),
	})
	if err := (Orca{}).Close(coord.Handle{Pane: "term_9"}); err != nil {
		t.Errorf("closing a stale handle: %v", err)
	}
}

// TestOrcaMakeCheckoutCreatesAtTheDigest: Orca chooses the path, the checkout is
// at the reviewed tree, and the default shell is closed before the reviewer starts.
func TestOrcaMakeCheckoutCreatesAtTheDigest(t *testing.T) {
	digest := "0123456789abcdef0123456789abcdef01234567"
	calls := stub(t, map[string]string{
		"worktree create": `{"ok":true,"result":{"worktree":{"path":"/orca/review","head":"` + digest + `","branch":"refs/heads/fs-review-t-1"}}}`,
	}, nil)

	dir, err := (Orca{}).MakeCheckout("/repo", digest, "fs-review-t-1-"+digest)
	if err != nil {
		t.Fatalf("make checkout: %v", err)
	}
	if dir != "/orca/review" {
		t.Errorf("dir = %q, want the path Orca made", dir)
	}
	if len(*calls) != 4 {
		t.Fatalf("made %d calls, want create, detach, delete branch then close", len(*calls))
	}
	create := strings.Join((*calls)[0], " ")
	for _, want := range []string{"worktree create", "--repo path:/repo", "--base-branch " + digest, "--setup skip", "--no-parent"} {
		if !strings.Contains(create, want) {
			t.Errorf("create = %q, want %q", create, want)
		}
	}
	if strings.Contains(create, "--branch") {
		t.Errorf("create = %q, want Orca's own branch name", create)
	}
	detach := strings.Join((*calls)[1], " ")
	if !strings.Contains(detach, "git -C /orca/review checkout --detach "+digest) {
		t.Errorf("second call = %q, want the review checkout detached", detach)
	}
	branch := strings.Join((*calls)[2], " ")
	if !strings.Contains(branch, "git -C /orca/review update-ref -d refs/heads/fs-review-t-1") {
		t.Errorf("third call = %q, want the review branch deleted", branch)
	}
	if closeShell := strings.Join((*calls)[3], " "); !strings.Contains(closeShell, "terminal close --worktree path:/orca/review --all") {
		t.Errorf("fourth call = %q, want the default terminal closed", closeShell)
	}
}

// TestOrcaMakeCheckoutRefusesTheWrongTree: a checkout at another commit is not
// the review's tree, and fs does not leave it behind.
func TestOrcaMakeCheckoutRefusesTheWrongTree(t *testing.T) {
	stub(t, map[string]string{
		"worktree create": `{"ok":true,"result":{"worktree":{"path":"/orca/review","head":"1111111111111111111111111111111111111111"}}}`,
	}, nil)

	if _, err := (Orca{}).MakeCheckout("/repo", "2222222222222222222222222222222222222222", "name"); err == nil {
		t.Fatal("a checkout at the wrong commit was accepted")
	}
}

// TestSameCommitAcceptsAnAbbreviatedDigest: dev-done may name a short commit.
func TestSameCommitAcceptsAnAbbreviatedDigest(t *testing.T) {
	full := "0123456789abcdef0123456789abcdef01234567"
	if !sameCommit(full, full[:7]) {
		t.Error("a short digest did not match its full head")
	}
	if sameCommit(full, "fedcba9") {
		t.Error("a different digest matched")
	}
}
