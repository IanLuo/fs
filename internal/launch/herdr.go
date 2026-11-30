// Package launch is fs's only contact with processes. It starts one agent in one
// terminal, asks whether that agent is still working, and closes it again.
//
// fs configures one launcher and there is no fallback between implementations.
// It is not a process supervisor: there is no retry, no restart, and no
// supervision loop. A launcher that fails is reported, because retrying a broken
// launcher is how a single instruction becomes a room full of agents.
package launch

import (
	"encoding/json"
	"fmt"
	"os/exec"
	"strings"

	"github.com/flagship-dev/flagship/internal/coord"
)

// Herdr starts agents in herdr panes. It is the launcher for hosts that still use
// herdr; Orca is the default.
type Herdr struct {
	// Bin is the herdr binary; empty means `herdr` from PATH.
	Bin string
}

// run is the seam the tests replace. It returns stdout.
var run = func(bin string, args ...string) ([]byte, error) {
	cmd := exec.Command(bin, args...) // #nosec G204 -- bin is fs's own launcher, args are fs's own words
	out, err := cmd.Output()
	if _, ok := err.(*exec.ExitError); ok && len(out) > 0 {
		// herdr writes its refusal to stdout as JSON; exec's own error text omits it.
		return out, fmt.Errorf("%w: %s", err, strings.TrimSpace(string(out)))
	}
	return out, err
}

func (h Herdr) bin() string {
	if h.Bin != "" {
		return h.Bin
	}
	return "herdr"
}

// Start splits a pane and starts the agent in it. The prompt is not delivered here:
// fs records the launch between the two calls, so the row exists before the agent
// can do anything a row would describe. See Prompt.
func (h Herdr) Start(spec coord.LaunchSpec) (coord.Handle, error) {
	bin := h.bin()
	args := []string{"pane", "split", "--current", "--direction", "down", "--cwd", spec.Dir, "--no-focus"}
	if spec.Session != "" {
		// The agent's identity travels in the environment, not in the prompt: the
		// prompt is prose it may summarise, and `fs plan` with no flags has to know
		// whose plan to answer.
		args = append(args, "--env", "FS_SESSION="+spec.Session)
	}
	out, err := run(bin, args...)
	if err != nil {
		return coord.Handle{}, fmt.Errorf("herdr pane split: %w", err)
	}
	var split struct {
		Result struct {
			Pane struct {
				PaneID string `json:"pane_id"`
			} `json:"pane"`
		} `json:"result"`
	}
	if err := json.Unmarshal(out, &split); err != nil {
		return coord.Handle{}, fmt.Errorf("herdr pane split: unreadable answer: %w", err)
	}
	pane := split.Result.Pane.PaneID
	if pane == "" {
		return coord.Handle{}, fmt.Errorf("herdr pane split returned no pane")
	}
	handle := coord.Handle{Pane: pane, Name: spec.Name, Dir: spec.Dir}

	if _, err := run(bin, "agent", "start", spec.Name, "--kind", spec.Kind, "--pane", pane); err != nil {
		_ = h.Close(handle) // do not leave a pane holding a bare shell
		return coord.Handle{}, fmt.Errorf("herdr agent start: %w", err)
	}
	return handle, nil
}

// Prompt hands the agent its work. herdr reports `agent_prompt_stalled` when an
// agent has not visibly started within the timeout, and that is a hint, not a
// verdict: an agent that truly never read the prompt never claims, so the round's
// lease decides, and killing the pane here would discard a reviewer that was merely
// slow to draw.
func (h Herdr) Prompt(handle coord.Handle, prompt string) error {
	_, err := run(h.bin(), "agent", "prompt", handle.Name, prompt, "--wait", "--timeout", "30000")
	return err
}

// List reports every live agent herdr knows, by pane. One call answers for a whole
// status listing or a whole reap pass, which is why the interface asks for a list
// and not a handle at a time.
//
// An agent herdr no longer lists is gone; that is not an error, it is the answer.
func (h Herdr) List() (map[string]string, error) {
	out, err := run(h.bin(), "agent", "list")
	if err != nil {
		return nil, fmt.Errorf("herdr agent list: %w", err)
	}
	var list struct {
		Result struct {
			Agents []struct {
				Name        string `json:"name"`
				PaneID      string `json:"pane_id"`
				AgentStatus string `json:"agent_status"`
			} `json:"agents"`
		} `json:"result"`
	}
	if err := json.Unmarshal(out, &list); err != nil {
		return nil, fmt.Errorf("herdr agent list: unreadable answer: %w", err)
	}
	live := map[string]string{}
	for _, a := range list.Result.Agents {
		if a.PaneID == "" {
			continue
		}
		status := coord.StatusIdle
		if strings.EqualFold(a.AgentStatus, coord.StatusWorking) {
			status = coord.StatusWorking
		}
		live[a.PaneID] = status
	}
	return live, nil
}

// Close closes the pane. A pane that is already gone is not an error: closing is
// idempotent, which is what lets reap run as often as anyone likes.
func (h Herdr) Close(handle coord.Handle) error {
	if handle.Pane == "" {
		return nil
	}
	if _, err := run(h.bin(), "pane", "close", handle.Pane); err != nil {
		if isGone(err) {
			return nil
		}
		return fmt.Errorf("herdr pane close %s: %w", handle.Pane, err)
	}
	return nil
}

// isGone recognises a close that failed because the thing was already absent.
// herdr says pane_not_found; Orca says terminal_not_found or stale.
func isGone(err error) bool {
	msg := err.Error()
	return strings.Contains(msg, "pane_not_found") ||
		strings.Contains(msg, "terminal_not_found") ||
		strings.Contains(msg, "terminal_handle_stale")
}
