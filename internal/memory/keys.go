package memory

import (
	"strconv"
	"strings"
)

// The six row kinds, and the six key prefixes. One prefix per kind because
// memstore's unique index is one key wide: `session:<sid>` is what makes a
// session spent, `claim:<tid>:<n>` is what makes a task held, and collapsing
// them into one row would silently drop one of the two invariants.
//
// A launch row is a fact about a process fs started, not a lock: it is written
// once, it never expires, and what it records is who fs told to do the work and
// where. Without it fs could not tell a round it opened from one it never
// opened, and closing a pane would mean closing somebody else's.
//
// A path row is a fact about where a project's work runs. It is appended like a
// launch row and never rewritten: a repo that moves is one new binding, and the
// newest one wins, so no task row is touched.
const (
	KindTask   = "fs.task"
	KindBind   = "fs.bind"
	KindClaim  = "fs.claim"
	KindEvent  = "fs.event"
	KindLaunch = "fs.launch"
	KindPath   = "fs.path"
	KindPref   = "fs.pref"
)

const (
	prefixTask    = "task"
	prefixSession = "session"
	prefixClaim   = "claim"
	prefixEvent   = "ev"
	prefixLaunch  = "launch"
	prefixPath    = "path"
	prefixPref    = "pref"
)

// TaskKey is the key of a task row.
func TaskKey(tid string) string { return prefixTask + ":" + tid }

// SessionKey is the key of a session's binding row.
func SessionKey(sid string) string { return prefixSession + ":" + sid }

// ClaimKey is the key every racer of one round computes identically. That is
// the whole point: the loser of a race learns it lost from memstore's refusal of
// this key, never from a comparison of its own.
func ClaimKey(tid string, round int) string {
	return prefixClaim + ":" + tid + ":" + strconv.Itoa(round)
}

// LaunchKey is the key of the record that fs started an agent for a task under a
// session id it chose. One per (task, session): fs never starts two agents for
// the same id, because the id is what the agent claims with.
func LaunchKey(tid, sid string) string {
	return prefixLaunch + ":" + tid + ":" + sid
}

// EventKey is the key of one report. The trailing index is per (task, session)
// so a session's reports append instead of colliding.
func EventKey(tid, sid string, n int) string {
	return prefixEvent + ":" + tid + ":" + sid + ":" + strconv.Itoa(n)
}

// PathKey is the key of one project-level directory binding. The project is in
// the key as well as the scope because memstore's unique index is one key wide:
// two projects appending `path:1` would otherwise collide. The index makes each
// write a new row, so the binding appends rather than being rewritten.
func PathKey(project string, n int) string {
	return prefixPath + ":" + project + ":" + strconv.Itoa(n)
}

// PrefKey is the key of one project-level agent preference: the ordered kinds a
// role is tried with. The project is in the key as well as the scope, and a role
// is one key wide, because memstore's unique index is one key wide: two projects
// appending `pref:1` would otherwise collide. The index makes each write a new
// row, so a preference appends rather than being rewritten.
func PrefKey(project, role string, n int) string {
	return prefixPref + ":" + project + ":" + role + ":" + strconv.Itoa(n)
}

// ParseTask returns the task a key belongs to: a task key names its task, a
// claim key names the task it holds, an event key names the task it reports on.
func ParseTask(key string) (string, bool) {
	p := strings.Split(key, ":")
	switch {
	case len(p) == 2 && p[0] == prefixTask:
		return p[1], p[1] != ""
	case len(p) == 3 && p[0] == prefixClaim:
		return p[1], p[1] != ""
	case len(p) == 4 && p[0] == prefixEvent:
		return p[1], p[1] != ""
	case len(p) == 3 && p[0] == prefixLaunch:
		return p[1], p[1] != ""
	}
	return "", false
}

// ParseSession returns the session a key names. A claim key names none: the
// claim key must be identical for every racer, so the holder is carried in the
// row's extra instead.
func ParseSession(key string) (string, bool) {
	p := strings.Split(key, ":")
	switch {
	case len(p) == 2 && p[0] == prefixSession:
		return p[1], p[1] != ""
	case len(p) == 4 && p[0] == prefixEvent:
		return p[2], p[2] != ""
	case len(p) == 3 && p[0] == prefixLaunch:
		return p[2], p[2] != ""
	}
	return "", false
}

// ParseRound returns the round a claim key names.
func ParseRound(key string) (int, bool) {
	p := strings.Split(key, ":")
	if len(p) != 3 || p[0] != prefixClaim {
		return 0, false
	}
	round, err := strconv.Atoi(p[2])
	if err != nil || round <= 0 {
		return 0, false
	}
	return round, true
}

// ParsePrefIndex returns the append index a preference key carries: what orders
// two rows written under the same clock reading.
func ParsePrefIndex(key string) (int, bool) {
	p := strings.Split(key, ":")
	if len(p) != 4 || p[0] != prefixPref {
		return 0, false
	}
	n, err := strconv.Atoi(p[3])
	if err != nil || n <= 0 {
		return 0, false
	}
	return n, true
}

// ParsePathIndex returns the append index a path key carries, which is what
// orders two bindings written under the same clock reading.
func ParsePathIndex(key string) (int, bool) {
	p := strings.Split(key, ":")
	if len(p) != 3 || p[0] != prefixPath {
		return 0, false
	}
	n, err := strconv.Atoi(p[2])
	if err != nil || n <= 0 {
		return 0, false
	}
	return n, true
}

// ParseEventIndex returns the per-session report index an event key carries.
func ParseEventIndex(key string) (int, bool) {
	p := strings.Split(key, ":")
	if len(p) != 4 || p[0] != prefixEvent {
		return 0, false
	}
	n, err := strconv.Atoi(p[3])
	if err != nil || n <= 0 {
		return 0, false
	}
	return n, true
}
