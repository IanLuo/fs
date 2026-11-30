package launch

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/flagship-dev/flagship/internal/coord"
)

// Orca starts agents in Orca workspaces. It is one launcher, selected at build
// time; it is never tried after another launcher fails.
//
// Start and Prompt are split for the same reason the interface splits them: fs
// records the launch row between them. Orca's own agent start can carry a prompt,
// but then the row would land after the agent had already been told what to do.
// Prompt therefore uses Orca mail, which is stored for the terminal and read by
// the agent. The agent sees the same prompt either way.

var (
	_ coord.Launcher      = Orca{}
	_ coord.CheckoutMaker = Orca{}
)

type Orca struct {
	// Bin is the orca binary; empty means `orca` from PATH.
	Bin string
}

func (o Orca) bin() string {
	if o.Bin != "" {
		return o.Bin
	}
	return "orca"
}

// Start launches a terminal agent and stops there. --surface terminal is not a
// preference here: a chat has no terminal handle, and fs closes and lists by that
// handle.
func (o Orca) Start(spec coord.LaunchSpec) (coord.Handle, error) {
	out, err := run(o.bin(), "agent", "launch",
		"--agent", spec.Kind,
		"--worktree", "path:"+spec.Dir,
		"--surface", "terminal",
		"--json",
	)
	if err != nil {
		return coord.Handle{}, fmt.Errorf("orca agent launch: %w", err)
	}
	var res struct {
		OK     bool `json:"ok"`
		Result struct {
			Outcome struct {
				Kind   string `json:"kind"`
				Handle string `json:"handle"`
			} `json:"outcome"`
		} `json:"result"`
		Error struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(out, &res); err != nil {
		return coord.Handle{}, fmt.Errorf("orca agent launch: unreadable answer: %w", err)
	}
	if !res.OK || res.Result.Outcome.Handle == "" {
		return coord.Handle{}, fmt.Errorf("orca agent launch: %s", orcaError(res.Error.Code, res.Error.Message))
	}
	if res.Result.Outcome.Kind != "terminal" {
		return coord.Handle{}, fmt.Errorf("orca agent launch returned a %s, not a terminal: fs needs a terminal handle", res.Result.Outcome.Kind)
	}
	return coord.Handle{Pane: res.Result.Outcome.Handle, Name: spec.Name, Dir: spec.Dir}, nil
}

// Prompt stores the work order in the agent's Orca mailbox. Orca types a note
// that names `orca orchestration check`; the agent reads the prompt from there.
// A refusal is returned to Dispatch, which does not treat it as a verdict.
func (o Orca) Prompt(handle coord.Handle, prompt string) error {
	if handle.Pane == "" {
		return fmt.Errorf("orca prompt: no terminal handle")
	}
	out, err := run(o.bin(), "orchestration", "send",
		"--to", handle.Pane,
		"--type", "dispatch",
		"--subject", handle.Name,
		"--body", prompt,
		"--json",
	)
	if err != nil {
		return fmt.Errorf("orca orchestration send %s: %w", handle.Pane, err)
	}
	var res struct {
		OK    bool `json:"ok"`
		Error struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(out, &res); err != nil {
		return fmt.Errorf("orca orchestration send %s: unreadable answer: %w", handle.Pane, err)
	}
	if !res.OK {
		return fmt.Errorf("orca orchestration send %s: %s", handle.Pane, orcaError(res.Error.Code, res.Error.Message))
	}
	return nil
}

// List reads Orca's worktree process listing and its terminals. The process
// listing names each terminal agent by its terminal handle (and by the tab:leaf
// pane key the terminal list also carries); a terminal with no agent yet is still
// a live pane, so it starts idle. One call for every agent, as the interface asks.
func (o Orca) List() (map[string]string, error) {
	psOut, err := run(o.bin(), "worktree", "ps", "--json")
	if err != nil {
		return nil, fmt.Errorf("orca worktree ps: %w", err)
	}
	termOut, err := run(o.bin(), "terminal", "list", "--json")
	if err != nil {
		return nil, fmt.Errorf("orca terminal list: %w", err)
	}
	var ps struct {
		OK     bool `json:"ok"`
		Result struct {
			Worktrees []struct {
				Agents []struct {
					PaneKey string `json:"paneKey"`
					Address string `json:"address"`
					State   string `json:"state"`
				} `json:"agents"`
			} `json:"worktrees"`
		} `json:"result"`
		Error struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(psOut, &ps); err != nil {
		return nil, fmt.Errorf("orca worktree ps: unreadable answer: %w", err)
	}
	if !ps.OK {
		return nil, fmt.Errorf("orca worktree ps: %s", orcaError(ps.Error.Code, ps.Error.Message))
	}
	var terms struct {
		OK     bool `json:"ok"`
		Result struct {
			Terminals []struct {
				Handle string `json:"handle"`
				TabID  string `json:"tabId"`
				LeafID string `json:"leafId"`
			} `json:"terminals"`
		} `json:"result"`
		Error struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(termOut, &terms); err != nil {
		return nil, fmt.Errorf("orca terminal list: unreadable answer: %w", err)
	}
	if !terms.OK {
		return nil, fmt.Errorf("orca terminal list: %s", orcaError(terms.Error.Code, terms.Error.Message))
	}

	byPane := map[string]string{}
	live := map[string]string{}
	for _, t := range terms.Result.Terminals {
		if t.Handle == "" {
			continue
		}
		live[t.Handle] = coord.StatusIdle
		if t.TabID != "" && t.LeafID != "" {
			byPane[t.TabID+":"+t.LeafID] = t.Handle
		}
	}
	for _, wt := range ps.Result.Worktrees {
		for _, a := range wt.Agents {
			handle := a.Address
			if !strings.HasPrefix(handle, "term_") {
				handle = byPane[a.PaneKey]
			}
			if handle == "" {
				continue
			}
			if strings.EqualFold(a.State, coord.StatusWorking) {
				live[handle] = coord.StatusWorking
			} else if _, ok := live[handle]; !ok {
				live[handle] = coord.StatusIdle
			}
		}
	}
	return live, nil
}

// Close closes the terminal Orca gave fs. A handle Orca no longer knows is
// already closed, which is what lets reap run as often as anyone likes.
func (o Orca) Close(handle coord.Handle) error {
	if handle.Pane == "" {
		return nil
	}
	if _, err := run(o.bin(), "terminal", "close", "--terminal", handle.Pane, "--json"); err != nil {
		if isGone(err) {
			return nil
		}
		return fmt.Errorf("orca terminal close %s: %w", handle.Pane, err)
	}
	return nil
}

// MakeCheckout creates the review's checkout in Orca. Orca chooses the path and
// records the workspace, so the path is the one an agent launch can select.
//
// worktree create opens a default terminal; it is closed before the reviewer is
// started, so the only agent in the checkout is the one fs records. The caller
// removes the checkout with git when the round ends; Orca drops the missing
// workspace from its listing.
func (o Orca) MakeCheckout(repo, digest, name string) (string, error) {
	out, err := run(o.bin(), "worktree", "create",
		"--repo", "path:"+repo,
		"--name", name,
		"--base-branch", digest,
		"--setup", "skip",
		"--no-parent",
		"--json",
	)
	if err != nil {
		return "", fmt.Errorf("orca worktree create: %w", err)
	}
	var res struct {
		OK     bool `json:"ok"`
		Result struct {
			Worktree struct {
				Path   string `json:"path"`
				Head   string `json:"head"`
				Branch string `json:"branch"`
			} `json:"worktree"`
		} `json:"result"`
		Error struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(out, &res); err != nil {
		return "", fmt.Errorf("orca worktree create: unreadable answer: %w", err)
	}
	dir := res.Result.Worktree.Path
	if !res.OK || dir == "" {
		return "", fmt.Errorf("orca worktree create: %s", orcaError(res.Error.Code, res.Error.Message))
	}
	if head := res.Result.Worktree.Head; head != "" && !sameCommit(head, digest) {
		o.removeCheckout(dir)
		return "", fmt.Errorf("orca worktree create: checkout is at %s, not %s", head, digest)
	}
	// Orca creates a branch for the checkout. A review is detached at the tree it
	// judges, so the reviewer cannot commit a change into the round it is closing.
	if _, err := run("git", "-C", dir, "checkout", "--detach", digest); err != nil {
		o.removeCheckout(dir)
		return "", fmt.Errorf("orca worktree create: cannot detach the review checkout: %w", err)
	}
	// The branch Orca made is now unreferenced by the checkout. Delete it so a
	// round does not leave a branch behind for every review it dispatched.
	if branch := res.Result.Worktree.Branch; branch != "" {
		if _, err := run("git", "-C", dir, "update-ref", "-d", branch); err != nil {
			o.removeCheckout(dir)
			return "", fmt.Errorf("orca worktree create: cannot delete the review branch %s: %w", branch, err)
		}
	}
	// This is the workspace's default shell, not an agent. A close failure is not
	// fatal: the reviewer still gets its own terminal, and the worktree removal
	// takes the workspace down.
	_, _ = run(o.bin(), "terminal", "close", "--worktree", "path:"+dir, "--all", "--json")
	return dir, nil
}

// removeCheckout is the rollback for a worktree fs started and cannot use.
func (o Orca) removeCheckout(dir string) {
	_, _ = run(o.bin(), "worktree", "rm", "--worktree", "path:"+dir, "--force", "--delete-branch", "--json")
}

// sameCommit accepts a full head and a digest that may be abbreviated, as the
// dev-done record allows.
func sameCommit(head, digest string) bool {
	if head == digest {
		return true
	}
	return len(digest) >= 7 && len(digest) < len(head) && strings.HasPrefix(head, digest)
}

func orcaError(code, message string) string {
	switch {
	case code != "" && message != "":
		return code + ": " + message
	case code != "":
		return code
	case message != "":
		return message
	default:
		return "refused"
	}
}
