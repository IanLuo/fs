// Package main is the `fs` command: ten verbs over shared memstore, and no
// policy of its own.
//
// This layer owns flags, the JSON envelope and the exit codes. Every decision —
// what a task is, who may claim it, what counts as evidence of completion —
// belongs to internal/coord, and every read and write belongs to
// internal/memory. Nothing here knows a key, a scope or a record.
package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/flagship-dev/flagship/internal/coord"
	"github.com/flagship-dev/flagship/internal/launch"
	"github.com/flagship-dev/flagship/internal/logging"
	"github.com/flagship-dev/flagship/internal/memory"
)

// helpBlocks is one entry per verb (add, claim, report, done, status) and the only
// copy of that verb's flags. The full usage and `fs <verb> --help` both print these
// blocks, so a flag cannot be described in one place and forgotten in the other.
var helpBlocks = []struct{ name, block string }{
	{"add", `  fs add    --project P --goal G --check C [--check C]... [--path DIR]
            (--spec DOC [--ac AC]... | --none WHY) [--review-of TID]
                                     Record a task. A task names the locked
                                     document it implements and the criteria it
                                     covers, or says why no document governs
                                     the change. A review task names none of
                                     the three: it inherits them from the
                                     development task it reviews. One open
                                     review per development task, until it has
                                     a verdict.`},
	{"claim", `  fs claim  --project P --session S [--task TID]
                                     Bind this session to one task and hold it.
                                     Without --task, the oldest eligible task.`},
	{"report", `  fs report --project P --session S --task TID --state S
            [--role dev|review|runtime] [--command C --exit N]
            [--digest D] [--note TEXT]
            [--slot spec|tests|regression] [--none '<why>']
                                     Record a report. This is also the
                                     keepalive: there is no renew verb.
                                     A dev-done needs --digest and an existing
                                     review task. --role defaults to the task's
                                     kind: review on a review task, dev on
                                     development work. --slot answers one of
                                     the three review questions on a pass or a
                                     fail; a spec slot no spec governs is
                                     --slot spec --none '<why>' instead.`},
	{"done", `  fs done   --project P --session S --task TID [--note TEXT]
                                     Complete a review. Refused unless this
                                     reviewer ran every declared check, each
                                     one passed, and the pass names the tree
                                     the developer finished. Refused too unless
                                     the review answers spec, tests and
                                     regression at that tree, each with a pass
                                     (or --none for a spec slot no spec governs).
                                     The directory it is run from is recorded
                                     and may not be the developer's checkout.`},
	{"dispatch", `  fs dispatch --project P --task TID [--kind pi|claude|codex] [--dir DIR]
              [--worktree] [--wait-seconds N] [--caller-pane PANE]
                                     Start one agent for one task. fs chooses the
                                     session id, starts the process, records the
                                     launch and returns. A launcher that fails is
                                     a refusal, never a retry. --wait-seconds asks
                                     fs to stay while the agent claims the task or
                                     reports. A window that expires without one
                                     is a refusal naming the pane and the session;
                                     the launch itself is always recorded.
                                     --worktree is for a review task: fs reads
                                     the developer's dev-done digest and makes
                                     the reviewer's checkout with git worktree
                                     add, then starts it there. fs removes that
                                     checkout at a close only while it is clean;
                                     a dirty one stays and the close names it.
                                     --caller-pane names the pane that asked, so
                                     the finished round can be addressed to it;
                                     it defaults to $HERDR_PANE_ID and is empty
                                     when neither is given.`},
	{"reap", `  fs reap    [--project P]         Close the agents fs started whose round is
                                     over: task closed, review verdict recorded,
                                     or lease lapsed. Working agents are left
                                     alone, and so is every pane fs did not open.`},
	{"path", `  fs path   --project P --path DIR
                                     Record where this project's work runs from
                                     now on. Appended, newest wins: a moved
                                     repository is one command, and no task row
                                     changes.`},
	{"pref", `  fs pref   --project P --role dev|review --agent KIND [--agent KIND]…
                                     Which agent kinds a role is tried with, in
                                     order, recorded as a row: dispatch uses the
                                     first, and the plan prints it in the command
                                     it names. A later row replaces the list.`},
	{"plan", `  fs plan   [--project P] [--session S] [--all] [--format json|table]
                                     The next step for every open task, derived
                                     from rows: one command to run, or why there
                                     is nothing to run. Read-only — fs starts
                                     nothing here, so a caller runs the command
                                     and asks again. A session sees its own task;
                                     inside a project, that project; --all or a
                                     directory in no project shows every project.`},
	{"status", `  fs status [--project P] [--session S] [--format json|table]
                                     What fs knows. A session sees only what its
                                     binding authorizes; the user sees every
                                     project. --format table lays the same report
                                     out for a human; the default is the JSON
                                     envelope.`},
}

// usageNotes hold for every verb, so they close the full usage instead of
// repeating inside each verb's own help.
const usageNotes = `States report accepts: progress, dev-done, pass, fail, blocked, refused.
A review answers three questions, one --slot each: spec, tests, regression.
Closed is written by fs done on success, never by report.
The store is $MEMSTORE_DB, else ~/.memstore/memory.db. fs owns no store of its own.
`

// usageText is the whole interface: ten verbs and nothing else.
func usageText() string {
	var b strings.Builder
	b.WriteString("Usage: fs <command> [flags]\n\n")
	for _, v := range helpBlocks {
		b.WriteString(v.block)
		b.WriteString("\n")
	}
	b.WriteString("\n")
	b.WriteString(usageNotes)
	return b.String()
}

// verbBlock is one verb's help. It is the same block the full usage prints, so the
// two cannot drift apart.
func verbBlock(verb string) (string, bool) {
	for _, v := range helpBlocks {
		if v.name == verb {
			return v.block + "\n", true
		}
	}
	return "", false
}

// logger is the running log: JSON to stderr, teed to a rotating file. It records
// ids and outcomes only, and never gates a decision. It is discarded until main
// sets it, so a test that calls run() logs nowhere.
var logger = slog.New(slog.NewJSONHandler(io.Discard, nil))

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

// launcher is the process view every verb uses. It is a variable so a cmd test can
// answer without running the host's herdr: a test that shells out to whatever is
// installed tests the machine, not fs.
var launcher coord.Launcher = launch.Herdr{}

// run parses one invocation and returns its exit code. It is a function rather
// than a body in main so the envelopes and the exit codes can be tested without
// starting a process.
func run(args []string, stdout, stderr io.Writer) int {
	args, verbose := stripVerbose(args)

	level, err := logging.ResolveLevel(os.Getenv("FS_LOG_LEVEL"), verbose)
	if err != nil {
		return emit(stdout, stderr, nil, usageErr{err.Error()}, usageText())
	}
	logger = logging.NewLogger(logDir(), level)

	if len(args) == 0 {
		return emit(stdout, stderr, nil, usageErr{"no command given"}, usageText())
	}
	verb, rest := args[0], args[1:]

	var data any
	switch verb {
	case "add":
		data, err = addCmd(rest)
	case "claim":
		data, err = claimCmd(rest)
	case "report":
		data, err = reportCmd(rest)
	case "done":
		data, err = doneCmd(rest)
	case "dispatch":
		data, err = dispatchCmd(rest)
	case "path":
		data, err = pathCmd(rest)
	case "pref":
		data, err = prefCmd(rest)
	case "plan":
		data, err = planCmd(rest)
	case "reap":
		data, err = reapCmd(rest)
	case "status":
		data, err = statusCmd(rest)
	case "help", "-h", "--help":
		// Help is an answer, not a refusal: the whole interface, exit 0.
		fmt.Fprint(stdout, usageText())
		return 0
	default:
		return emit(stdout, stderr, nil, usageErr{fmt.Sprintf("unknown command %q", verb)}, usageText())
	}

	// A verb asking to be described (`fs add --help`) is answered, not refused.
	var asked helpErr
	if errors.As(err, &asked) {
		if block, ok := verbBlock(asked.verb); ok {
			fmt.Fprint(stdout, block)
			return 0
		}
	}

	code := emit(stdout, stderr, data, err, usageText())
	if err != nil {
		logger.Warn("command refused", "verb", verb, "reason", err.Error())
		return code
	}
	logger.Info("command", "verb", verb)
	return code
}

// addCmd records one task. The user owns the intent: goal, project scope, the
// checks a reviewer must run.
func addCmd(args []string) (any, error) {
	fs := newFlags("add")
	project := fs.String("project", "", "project scope the task belongs to")
	goal := fs.String("goal", "", "what the task is for")
	path := fs.String("path", "", "the worktree the task runs in, if it has one")
	reviewOf := fs.String("review-of", "", "the development task this review reviews")
	spec := fs.String("spec", "", "the locked document this task implements; absolute, and carrying a specs:locked: marker")
	none := fs.String("none", "", "why no locked document governs this change")
	var checks repeated
	fs.Var(&checks, "check", "a command a reviewer must run to complete the task; repeatable")
	var acs repeated
	fs.Var(&acs, "ac", "an acceptance criterion of the document this task covers; repeatable")
	if err := parse(fs, args); err != nil {
		return nil, err
	}

	s, err := openStore()
	if err != nil {
		return nil, err
	}
	defer s.Close()

	return coord.Add(s, coord.AddInput{
		Project: *project, Goal: *goal, Checks: checks, Path: *path, ReviewOf: *reviewOf,
		Spec: *spec, AC: acs, NoSpec: *none,
	})
}

// claimCmd binds a session to one task and holds it. Without --task it takes the
// oldest eligible one.
func claimCmd(args []string) (any, error) {
	fs := newFlags("claim")
	project := fs.String("project", "", "project scope to claim in")
	session := fs.String("session", "", "this agent session's stable identity")
	task := fs.String("task", "", "claim this task rather than the next eligible one")
	if err := parse(fs, args); err != nil {
		return nil, err
	}

	s, err := openStore()
	if err != nil {
		return nil, err
	}
	defer s.Close()

	return coord.Claim(s, coord.ClaimInput{Project: *project, Session: *session, Task: *task})
}

// reportCmd records one report. It is also the writer's keepalive.
func reportCmd(args []string) (any, error) {
	fs := newFlags("report")
	project := fs.String("project", "", "project scope the task belongs to")
	session := fs.String("session", "", "this agent session's stable identity")
	task := fs.String("task", "", "the task this session holds")
	state := fs.String("state", "", "progress, dev-done, pass, fail, blocked or refused")
	role := fs.String("role", "", "who is reporting: dev, review or runtime; defaults to the task's kind")
	command := fs.String("command", "", "the exact check that was run")
	digest := fs.String("digest", "", "a short digest of what the check produced")
	note := fs.String("note", "", "one bounded line of context")
	slot := fs.String("slot", "", "the review question this report answers: spec, tests or regression")
	none := fs.String("none", "", "the reason no spec governs the change; answers --slot spec instead of a run")
	var exit *int
	fs.Func("exit", "the check's exit code", func(v string) error {
		n, err := strconv.Atoi(v)
		if err != nil {
			return fmt.Errorf("exit %q is not a number", v)
		}
		exit = &n
		return nil
	})
	if err := parse(fs, args); err != nil {
		return nil, err
	}

	s, err := openStore()
	if err != nil {
		return nil, err
	}
	defer s.Close()

	return coord.Report(s, coord.ReportInput{
		Project: *project, Session: *session, Task: *task, State: *state, Role: *role,
		Command: *command, Exit: exit, Digest: *digest, Note: *note,
		Slot: *slot, None: *none,
	})
}

// doneCmd asks the completion gate. Only a reviewer's passing, independently run
// checks close a task.
func doneCmd(args []string) (any, error) {
	fs := newFlags("done")
	project := fs.String("project", "", "project scope the task belongs to")
	session := fs.String("session", "", "this reviewer session's stable identity")
	task := fs.String("task", "", "the review task this session holds")
	note := fs.String("note", "", "one bounded line of context")
	if err := parse(fs, args); err != nil {
		return nil, err
	}

	s, err := openStore()
	if err != nil {
		return nil, err
	}
	defer s.Close()

	// The directory the reviewer signs from is recorded and checked against the
	// developer's checkout, so a signature whose directory cannot be named is a
	// refusal: the one fact this gate compares would be missing.
	dir, err := os.Getwd()
	if err != nil {
		return nil, fmt.Errorf("cannot say which directory this signature is from: %w", err)
	}

	return coord.Done(s, coord.DoneInput{Project: *project, Session: *session, Task: *task, Note: *note, Dir: dir})
}

func dispatchCmd(args []string) (any, error) {
	fs := newFlags("dispatch")
	project := fs.String("project", "", "the project scope the task lives in")
	task := fs.String("task", "", "the task to start an agent for")
	// Empty is "the caller named none": coord then reads the project's recorded
	// list and falls back to pi. A non-empty default here would be a kind the
	// caller never asked for, and the preference could never be read.
	kind := fs.String("kind", "", "agent kind; the project's pref list, else pi")
	dir := fs.String("dir", "", "where the agent works; defaults to the task's recorded path")
	waitSeconds := fs.Int("wait-seconds", 0,
		"stay this many seconds for the agent to claim the task or report; 0 returns at once")
	worktree := fs.Bool("worktree", false, "on a review task, make the reviewer's checkout at the developer's digest and start it there")
	callerFlag := fs.String("caller-pane", "", "the pane that asked for this launch; defaults to $HERDR_PANE_ID")
	if err := parse(fs, args); err != nil {
		return nil, err
	}
	if *project == "" || *task == "" {
		return nil, usageErr{"dispatch: --project and --task are required"}
	}
	caller := *callerFlag
	given := false
	fs.Visit(func(f *flag.Flag) { given = given || f.Name == "caller-pane" })
	if !given {
		// The harness exports its own pane id; a launcher may not, and fs never
		// invents one.
		caller = os.Getenv("HERDR_PANE_ID")
	}
	if *waitSeconds < 0 {
		return nil, usageErr{"dispatch: --wait-seconds cannot be negative"}
	}

	s, err := openStore()
	if err != nil {
		return nil, err
	}
	defer s.Close()

	return coord.Dispatch(s, coord.DispatchInput{
		Project: *project, Task: *task, Kind: *kind, Dir: *dir,
		Wait:     time.Duration(*waitSeconds) * time.Second,
		Worktree: *worktree,
		Caller:   caller,
	}, launcher)
}

// pathCmd binds a project to a directory. It appends, so a repository that moved
// is one command: dispatch resolves the newest binding before a task's own path,
// and no task row is touched.
func pathCmd(args []string) (any, error) {
	fs := newFlags("path")
	project := fs.String("project", "", "the project scope the directory belongs to")
	path := fs.String("path", "", "the directory this project's work runs in; made absolute")
	if err := parse(fs, args); err != nil {
		return nil, err
	}

	s, err := openStore()
	if err != nil {
		return nil, err
	}
	defer s.Close()

	return coord.SetPath(s, coord.PathInput{Project: *project, Path: *path})
}

func reapCmd(args []string) (any, error) {
	fs := newFlags("reap")
	project := fs.String("project", "", "one project; omit for every project")
	if err := parse(fs, args); err != nil {
		return nil, err
	}

	s, err := openStore()
	if err != nil {
		return nil, err
	}
	defer s.Close()

	return coord.Reap(s, coord.ReapInput{Project: *project}, launcher)
}

// planCmd answers what to run next, from the same rows status reads. It launches
// nothing: the answer is a command, and running it is the caller's act.
func planCmd(args []string) (any, error) {
	fs := newFlags("plan")
	project := fs.String("project", "", "one project; omit for the directory you stand in")
	session := fs.String("session", sessionDefault(), "this agent session's stable identity")
	all := fs.Bool("all", false, "every project, wherever you stand")
	format := fs.String("format", "json", "json, or table for a human-readable view")
	if err := parse(fs, args); err != nil {
		return nil, err
	}
	if *format != "json" && *format != "table" {
		return nil, usageErr{fmt.Sprintf("plan: unknown format %q: one of json, table", *format)}
	}

	s, err := openStore()
	if err != nil {
		return nil, err
	}
	defer s.Close()

	cwd, _ := os.Getwd()
	report, err := coord.Plan(s, coord.StatusInput{Project: *project, Session: *session, Cwd: cwd, All: *all, Launcher: launcher})
	if err != nil {
		return nil, err
	}
	if report.Warning != "" {
		logger.Warn("process view unavailable", "reason", report.Warning)
	}
	if *format == "table" {
		return tableOutput(renderPlan(report)), nil
	}
	return report, nil
}

// prefCmd records which agent kinds a role is tried with, in order.
func prefCmd(args []string) (any, error) {
	fs := newFlags("pref")
	project := fs.String("project", "", "project scope the preference belongs to")
	role := fs.String("role", "", "which work it applies to: dev or review")
	var agents repeated
	fs.Var(&agents, "agent", "an agent kind to try, in order; repeatable")
	if err := parse(fs, args); err != nil {
		return nil, err
	}

	s, err := openStore()
	if err != nil {
		return nil, err
	}
	defer s.Close()

	return coord.SetPref(s, coord.PrefInput{Project: *project, Role: *role, Agents: agents})
}

// sessionDefault is the session the pane was started with. dispatch records it in
// the pane's environment, so an agent that was handed work does not repeat an
// identifier it has no way to learn. Empty is no session, and a verb that needs one
// still refuses without it.
func sessionDefault() string {
	return strings.TrimSpace(os.Getenv("FS_SESSION"))
}

// statusCmd answers what fs knows, from rows alone. The default answer is the JSON
// envelope every other verb prints; --format table is the same answer laid out for
// a human, so nobody has to read JSON to see who is on what.
func statusCmd(args []string) (any, error) {
	fs := newFlags("status")
	project := fs.String("project", "", "one project; omit for every project")
	session := fs.String("session", "", "this agent session's stable identity")
	format := fs.String("format", "json", "json, or table for a human-readable view")
	if err := parse(fs, args); err != nil {
		return nil, err
	}
	if *format != "json" && *format != "table" {
		return nil, usageErr{fmt.Sprintf("status: unknown format %q: one of json, table", *format)}
	}

	s, err := openStore()
	if err != nil {
		return nil, err
	}
	defer s.Close()

	report, err := coord.Status(s, coord.StatusInput{Project: *project, Session: *session, Launcher: launcher})
	if err != nil {
		return nil, err
	}
	if report.ProcessWarning != "" {
		logger.Warn("process view unavailable", "reason", report.ProcessWarning)
	}
	if *format == "table" {
		return tableOutput(renderStatus(report, s.Now())), nil
	}
	return report, nil
}

// openStore opens the shared memstore file. A store that cannot be opened is a
// refusal: fs does not fall back to another source of coordination state.
func openStore() (*memory.Store, error) {
	return memory.Open("")
}

// newFlags builds a flag set whose parse errors become refusals with an exit code.
// The set prints nothing itself: fs's answers go out as JSON, not as usage noise.
func newFlags(name string) *flag.FlagSet {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	fs.Usage = func() {}
	return fs
}

// parse runs the flag set and turns flag's error into a usage refusal. `--help`
// is not a refusal: flag reports it as ErrHelp, and the verb answers it.
func parse(fs *flag.FlagSet, args []string) error {
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return helpErr{fs.Name()}
		}
		return usageErr{fs.Name() + ": " + err.Error()}
	}
	if fs.NArg() > 0 {
		return usageErr{fmt.Sprintf("%s: unexpected argument %q", fs.Name(), fs.Arg(0))}
	}
	return nil
}

// repeated collects a flag given more than once, in order. --check is repeatable
// because a task may need several checks and each one is required.
type repeated []string

func (r *repeated) String() string { return fmt.Sprint([]string(*r)) }

func (r *repeated) Set(v string) error {
	*r = append(*r, v)
	return nil
}

// stripVerbose pulls the global -v/--verbose out of the args before a verb's own
// flag set sees them, so one flag works for every verb without being declared
// five times.
func stripVerbose(args []string) ([]string, bool) {
	out := make([]string, 0, len(args))
	verbose := false
	for _, a := range args {
		if a == "-v" || a == "--verbose" {
			verbose = true
			continue
		}
		out = append(out, a)
	}
	return out, verbose
}

// logDir is the running log's directory, resolved without creating anything: the
// sink creates it on its first write, so a refusal path that never logs touches
// nothing on disk.
func logDir() string {
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return filepath.Join(home, ".fs", "logs")
}
