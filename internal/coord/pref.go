package coord

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/flagship-dev/flagship/internal/memory"
)

// prefAttempts bounds the append loop, for the same reason pathAttempts does: a
// retry exists for the one case where two writers computed the same index, and a
// fresher read shows the row that won.
const prefAttempts = 3

// PrefInput is one project-level preference: which agent kinds a role is tried
// with, in order. It is a row, not settings in a file, because the party that
// reads it is the party that dispatches, and both read the same store.
type PrefInput struct {
	Project string
	Role    string
	Agents  []string
}

// AgentPref is one preference as a reader sees it: the whole list, newest row.
type AgentPref struct {
	Project string     `json:"project"`
	Role    string     `json:"role"`
	Agents  []string   `json:"agents"`
	At      *time.Time `json:"at,omitempty"`
}

// prefExtra is a preference row's extra: which project and role, and the kinds.
type prefExtra struct {
	Project string   `json:"project"`
	Role    string   `json:"role"`
	Agents  []string `json:"agents"`
}

// prefRoles are the two kinds of work a task can be, and the only roles a
// preference can be written for: a list for any other name would be read by
// nobody.
var prefRoles = map[string]bool{KindDev: true, KindReview: true}

// SetPref records the ordered agent kinds one role is tried with, by appending one
// row. Nothing is updated: a preference that changed is a new row, and the newest
// row is the whole list, so two readers cannot see half of one and half of another.
func SetPref(s *memory.Store, in PrefInput) (AgentPref, error) {
	if err := memory.ValidProject(in.Project); err != nil {
		return AgentPref{}, err
	}
	role := strings.TrimSpace(in.Role)
	if !prefRoles[role] {
		return AgentPref{}, fmt.Errorf("role %q is not one of dev, review", role)
	}
	if len(in.Agents) == 0 {
		return AgentPref{}, errors.New("no agent: --agent is required, and repeatable in the order to try")
	}
	agents := make([]string, 0, len(in.Agents))
	seen := map[string]bool{}
	for _, a := range in.Agents {
		a = strings.TrimSpace(a)
		if err := memory.ValidID("agent kind", a); err != nil {
			return AgentPref{}, err
		}
		if seen[a] {
			return AgentPref{}, fmt.Errorf("agent kind %q is listed twice: a fallback that repeats itself cannot fall back", a)
		}
		seen[a] = true
		agents = append(agents, a)
	}

	scope := memory.Scope(in.Project)
	extra, err := json.Marshal(prefExtra{Project: in.Project, Role: role, Agents: agents})
	if err != nil {
		return AgentPref{}, err
	}
	text := fmt.Sprintf("%s work tries %s", role, strings.Join(agents, ", "))

	for attempt := 0; attempt < prefAttempts; attempt++ {
		rows, err := s.Rows(scope)
		if err != nil {
			return AgentPref{}, err
		}
		n := maxPrefIndex(rows, role) + 1
		now := s.Now()
		if err := s.PutPref(scope, in.Project, role, n, text, string(extra)); err != nil {
			if errors.Is(err, memory.ErrDuplicate) {
				continue
			}
			return AgentPref{}, err
		}
		at := now
		return AgentPref{Project: in.Project, Role: role, Agents: agents, At: &at}, nil
	}
	return AgentPref{}, fmt.Errorf("project %s: lost three times to another writer; the preference was not recorded", in.Project)
}

// maxPrefIndex is the highest index a role has, or 0 when it has none.
func maxPrefIndex(rows []memory.Row, role string) int {
	best := 0
	for _, r := range rows {
		if r.Kind != memory.KindPref {
			continue
		}
		var ex prefExtra
		if err := json.Unmarshal([]byte(r.Extra), &ex); err != nil || ex.Role != role {
			continue
		}
		if n, ok := memory.ParsePrefIndex(r.OriginID); ok && n > best {
			best = n
		}
	}
	return best
}

// prefAgents is the list a role is tried with, newest row first, or nil when the
// project never recorded one. The order is the row's timestamp and then its append
// index, so two rows written under one clock reading still have an order.
func prefAgents(rows []memory.Row, role string) []string {
	var (
		best  []string
		at    time.Time
		index int
		found bool
	)
	for _, r := range rows {
		if r.Kind != memory.KindPref {
			continue
		}
		var ex prefExtra
		if err := json.Unmarshal([]byte(r.Extra), &ex); err != nil || ex.Role != role || len(ex.Agents) == 0 {
			continue
		}
		n, _ := memory.ParsePrefIndex(r.OriginID)
		if found && !newerPath(r.Ts, n, at, index) {
			continue
		}
		best, at, index, found = ex.Agents, r.Ts, n, true
	}
	return best
}

// stateLaunchFailed is recorded when a launcher refuses to start an agent kind for
// a task. Nothing ran and nothing claimed, so the row says only that: which kind,
// why, and when. No caller writes it, and the plan reads it to move to the kind
// after it rather than ordering the same failure again.
const stateLaunchFailed = "launch-failed"

// PlanKindFailed is the state of a task whose every recorded agent kind failed to
// start. Nothing is dispatched: a fourth attempt at a broken launcher is not a step.
const PlanKindFailed = "blocked-on-kind"

// failedKinds are the kinds that could not be started in this attempt. An attempt
// begins at the newest claim or dev-done: a failure recorded before it describes a
// dispatch that has been replaced.
func failedKinds(events []Evidence, claim memory.Claim, held bool) map[string]bool {
	since := time.Time{}
	if held {
		since = claim.At
	}
	if at := doneAt(events); at.After(since) {
		since = at
	}
	out := map[string]bool{}
	for _, ev := range events {
		if ev.State != stateLaunchFailed || ev.Agent == "" || ev.At == nil {
			continue
		}
		if !ev.At.After(since) {
			continue
		}
		out[ev.Agent] = true
	}
	return out
}

// pickKind is the agent a dispatch starts: the kind the caller named, else the first
// recorded kind that has not failed in this attempt, else the built-in default.
// `exhausted` says the project listed kinds and every one of them failed.
func pickKind(rows []memory.Row, events []Evidence, t Task, claim memory.Claim, held bool, named string) (kind string, failed map[string]bool, exhausted bool) {
	if named != "" {
		return named, nil, false
	}
	cands := prefAgents(rows, t.Kind)
	if len(cands) == 0 {
		return "pi", nil, false
	}
	failed = failedKinds(events, claim, held)
	for _, k := range cands {
		if failed[k] {
			continue
		}
		return k, failed, false
	}
	return "", failed, true
}

// recordKindFailure writes the fact that an agent kind could not be started for a
// task, so the next dispatch asks for the next kind instead. It is one row: the
// failure is history the moment it is written, and nothing is repaired.
func recordKindFailure(s *memory.Store, scope string, ix *memory.Index, tid, sid, kind string, cause error) error {
	extra, err := json.Marshal(eventExtra{
		State: stateLaunchFailed,
		Agent: kind,
		Note:  kind + ": " + cause.Error(),
	})
	if err != nil {
		return err
	}
	return s.PutEvent(scope, tid, sid, ix.MaxEvent(tid, sid)+1, stateLaunchFailed+": "+kind, string(extra))
}

// nextKind is the kind after the one that just failed, or "" when the list is spent.
func nextKind(cands []string, failed map[string]bool, skip string) string {
	for _, k := range cands {
		if k == skip || failed[k] {
			continue
		}
		return k
	}
	return ""
}
