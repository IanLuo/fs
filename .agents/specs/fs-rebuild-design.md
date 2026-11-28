<!-- specs:locked:8531695 2026-11-28 type=system-design -->

## Link contract
- **upstream** (this doc relies on): .agents/specs/fs-rebuild.md
- **referrers** (must cite this when they change): /Users/ianluo/Documents/apps/skills/skills/flagship/SKILL.md

# System design — fs coordination over shared memstore
## R1 Components & ownership
- **User** — owns task intent and authorization: goal, project scope, acceptance criteria, the checks a reviewer must run.
- **fs CLI** — owns coordination *policy*: validation, the session binding, the claim protocol, the completion gate, status formatting, and the one launcher call an initiator asks for. It starts at most one agent per dispatch and records what it started; it refuses to inspect conversation contents, run project checks, supervise a process, or keep any local record.
- **memstore** — owns durable rows and one atomic primitive: `Put` refuses a duplicate `(origin, origin_id)` inside its own transaction. fs adds **no memstore API, table, column or migration**; the rebuilt fs is a pure client of what exists today.
- **Harness/runtime** — owns a fresh context and worktree per task; fs mints the session identity when it dispatches. Refuses to reuse an identity across tasks.
- **Development agent** — owns one claimed task. Refuses any task it is not bound to; cannot verify its own work.
- **Review agent** — owns the one review task its development task has, in a separate context and a detached worktree. Receives the contract, the document the task implements with the criteria it covers, the diff and bounded evidence; refuses the developer transcript or conclusion.
- **Repository and check tools** — the subject of the work and the executor of checks. Refuse to be a coordination store.

## R2 Data model
- Every fs row lives in `scope = "fs:<project>"`, with `origin = "fs"` and `origin_id` = its coordination key. No other scope is read or written.
- **Six kinds, one job each:**

| kind | the row asserts | `origin_id` | `extra` |
|---|---|---|---|
| `fs.task` | this work exists | `task:<tid>` | goal, checks[], spec, ac[], no_spec_reason, project_path, parent_dev, goal_hash |

- **`project_path` is absolute.** A task's row records where its work runs, so `--path .` is resolved at write time: a relative path would be resolved against whoever reads it, and would name nothing.
| `fs.bind` | this session is used up | `session:<sid>` | task, session |
| `fs.claim` | this task is held at round N | `claim:<tid>:<n>` | task, session, round, ttl_s, base |
| `fs.event` | something happened | `ev:<tid>:<sid>:<n>` | state, role, command, exit, digest, note, round, slot |
| `fs.launch` | fs started this agent | `launch:<tid>:<sid>` | task, session, kind, role, pane, name, dir, at |
| `fs.path` | this project's work runs here now | `path:<project>:<n>` | project, path |

- **`fs.bind` exists to be refused.** It is written once per session, before any claim, so a second task for that session fails on memstore's own unique index. A session is spent by construction, not by remembering to check.
- **`fs.claim` exists to be refused for the same reason.** `claim:<tid>:<n>` is a key every racer computes identically, so exactly one insert wins and the loser is told by `ErrDuplicateOrigin`.
- **A claim records the tree its work starts from.** `base` is the checkout's `HEAD`, read when the claim is written, because that is the only moment fs sees the starting point without asking the developer — by `dev-done` the change is already committed and the start is behind it. The read is best effort and never gates the claim: a task with no recorded path, a path that is not absolute, a directory that is not a repository and a git that cannot answer all leave it empty, and a round with no base names no diff. A reader takes the oldest claim's base, because work that started before a lapse started there.
- **Liveness is derived, never written.** A claim of round *n* is live while some row by its session is newer than `now − ttl_s`. There is no "expire" write, no cleanup job, and no flag two readers can disagree about.
- **Status keeps the verdict and the fact.** A stale observation reports `state: unknown` — expiry is not evidence — while `reported` carries the state that observation last gave, beside `age_seconds`. Two fields because they are two facts: dropping `reported` makes a finished agent and a vanished one indistinguishable.
- **A report is the record.** status returns every report a task carries, newest first and bounded, whatever role wrote it: a development report's note and digest are what a session taking over reads to find where the work stopped, and a review run is what closed it. Context does not survive a dead session; a report does, because the row outlives the process. No transcript exists, so none is reported.
- **The standard is carried by the task.** A task records the document it implements and the criteria it covers; absent criteria mean the whole document. It records the reason it implements none when that is the case, and names exactly one of the two — a task that names both, or neither, is refused. A review task inherits both from the development task it reviews, so the reviewer checks the standard the work was commissioned against, not the one it would have chosen. The document is an absolute path that existed and carried a `specs:locked:` marker when the task was written; whether it still exists is a question for the reader, like any recorded path. That marker is the only line of another regime's format fs reads, and it is read once, at write.
- **A review answer is a report.** The three questions are `fs.event` rows told apart by `slot`: `spec`, `tests`, `regression`. Each is answered `pass`, `fail`, or `blocked` with a reason, at the commit it answers; `none` is the spec slot's gap and is written by `--none` alone. The newest answer per slot per session is the answer, an answer for another commit is not an answer, and the role must be `review` on a review task. There is no seventh kind because the answer is a report, and the event row already carries the role, the state, the digest and the note.
- **A launch record is the authority a claim needs.** It is written once, before the agent is told anything, and it never expires. It is the record that fs started this task under this session: a claim from a session with no `launch:<tid>:<sid>` row for the task is refused before the bind, naming the session, and a claim naming no task resolves it from that row. It is also why closing a pane is safe only when there is a record that fs opened it — without the row, "close the agent for this task" means "close whatever is in this pane" — and what makes reap idempotent: the record stays, the process does not. The launch also records the session identity fs minted, so an agent that never claims is still attributable.
- **The keepalive is any write.** `fs report` is the heartbeat; there is no separate renew verb and no separate heartbeat row.
- **A project location is appended, never updated.** `fs path` writes one row per call, in the project's own scope, and the newest wins by timestamp and then by append index. Without it a repository that moved would need every task row rewritten, when the only fact that changed is the project's directory. Dispatch resolves `--dir`, then this binding, then the task's own `project_path`, and refuses before starting anything when the answer is not an existing directory.
- **Locations are checked where they are used.** A recorded path is a fact about write time; whether it still exists is a question for the reader. Dispatch asks it once, before a process exists, and names the task and the path — an answer `fork/exec` cannot give.
- **Completion is terminal.** `fs done` closes the task row via `CloseMemory`, removes the review checkout it made while that checkout is clean, and names one it kept; a closed task is never reopened. Re-work is a new task.
- **Empty record refused before writing:** no goal, no project scope, no declared check, no session identity, no launch record for the task; a task naming neither a locked document nor a reason it has none, and one naming both; a document path that is missing, relative, or carries no `specs:locked:` marker.
- **Rejected:** caching derived state, a local index, a second store, direct SQL, an fs-owned schema.

## R3 Boundaries & interfaces
- **The claim protocol — the only intricate part, and the one place a "simplification" breaks safety.** `fs claim`:
  0. Reads only: the session must have a `launch:<tid>:<sid>` row for the task. With no task named, the task is the one that row names; with no row, refuse naming the session. Nothing is written here.
  1. `Put` `session:<sid>` → duplicate means the session is spent: refuse, write nothing else.
  2. Read the task's rows: current round = max seen; is round *current* live (by the rule above)?
  3. Live by another session → refuse, naming the holder and expiry.
  4. Live by me → already mine; success, and the `report` that follows keeps it alive.
  5. Otherwise `Put` `claim:<tid>:<round+1>` → duplicate means another racer won: retry from step 2, at most 3 attempts, then refuse.
  6. A failure after step 1 leaves the session burned and holding nothing. That is safe and accepted: the harness starts a new session.
- **Why two rows for one claim.** `Put` enforces exactly one unique key, so "one task per session" and "one holder per task" need one row each. Each row exists to be refused. Collapsing them into one row silently drops one invariant.
- **Never replace the claim with read-then-write.** A stale read may cost a refusal and a retry; it must never be able to produce two winners. A test fails if the protocol stops using `ErrDuplicateOrigin` as its arbiter.
- **fs → memstore surface used: `Put`, `Recent`, `CloseMemory`, `Close`.** Nothing else, and nothing new.
- **Who owns time.** fs computes liveness from row timestamps against one host clock. Two hosts would need a different rule; V1 is one host, stated as an assumption rather than discovered later.
- **fs → harness.** A claim without a session is refused, and so is one whose session has no launch record for the task: `fs dispatch` is the only way a worker session starts, and it mints the identity and hands it over. A claim with no task named resolves it from the launch record. The launcher still supplies the directory the work runs in.
- **The dispatch protocol, and why it is six steps not two.** `fs dispatch` starts an agent and returns; watching it is a separate, chosen step:
  1. **Read only.** Does the task exist, is it closed, does a live claim hold it, is the agent already launched for it still running, is there a directory to work in, and — for a review — does the development task record a `dev-done` commit? Every refusal happens here, so a typo cannot leave an orphan process. "Still running" is answered by the launcher, never by the launch time: a lapsed lease means the session stopped writing, and silence is not death.
  2. **Resolve the directory.** A review gets a checkout fs makes: `git worktree add --detach <commit>` in a sibling directory named from the commit, with no branch and committed state only; a review is never started in a directory fs did not make from that commit. A development task gets the resolved `--dir`, then the project's binding, then the task's own recorded path, and a path that is not an existing directory is refused, naming the task and the path. A refusal after the checkout is made removes it again, because a refusal must not leave what the round exists to remove.
  3. **Start one agent, and stop there.** One launcher call makes the pane and starts the agent in it; the agent is not handed the work yet. A failure is reported and not retried, because a broken launcher retried is a room full of agents burning tokens.
  4. **Record the launch, before the agent is told anything.** Kind, pane, name, directory, time and the minted session id. If this write fails, the agent is closed again: a process fs cannot account for is exactly what reap exists to prevent. The record comes first because the prompt call returns only when the agent finishes its turn: a row written after it arrives after whatever the agent did with it, and a round can end inside that turn — the close then finds no launch to remove the checkout from, which is the defect the first real round found and no test had. A launch whose pane the launcher no longer lists is over, and a later dispatch replaces it and names the attempt it ends; a pane still listed is a worker, whatever its lease says.
  5. **Hand over the prompt.** A failure is not a verdict. A launcher reports a stalled prompt when the agent has not visibly drawn its first frame, and an agent that truly never read the prompt never claims, so the round's lease decides and the pane stays open — a slow start must not be killed.
  6. **Wait only when asked.** With `--wait-seconds N` fs stays up to N seconds for one signal from that session — its claim or its first report. The default is to record and return, because a pane that exists is not evidence that the agent took the prompt and fs has no way to know without waiting. An expired window is a refusal naming the pane and the session, never a row and never a flag on the answer, because the row is written before the window opens and would be describing its own future.
  The agent then claims itself with the identity in its prompt. fs starts the process; fs does not claim on its behalf, so the bind stays the agent's own write.
- **Reap closes a round, never a worker.** A launch's round is over when the task is closed, when this session has recorded a negative verdict — `fail` or `blocked`, a review answer included — at the round the task is held at now, or when its lease has lapsed and it holds nothing. The scan looks past the newest word: the gate refuses to close until every question passes, so a question answered `fail` decided the round when it was written, and answers to the other questions in the same round do not reopen it. A `refused` record is the completion gate declining to close, not a verdict, so it never ends a round. A live claim outranks an older verdict: a verdict written before the claim that holds the task now, or before the newest `dev-done` of the development task it reviews, belongs to a round already replaced, so it is history rather than a reason to close the pane under it. That is what keeps a reviewer that re-claimed after a lapse alive: it is working the next round. An agent herdr calls working is never closed; an agent herdr no longer lists is already gone; a pane with no launch row is never touched. Closing is an action, not a fact, so reap writes no row and stays idempotent. Reap removes the round's checkout when fs made it and it is clean, and names one it kept. An initiator calls reap — `cap` today — and fs never reaps on a timer or from another verb, because fs owns no clock.
- **The prompt is fs's, not the harness's.** It carries the store (`MEMSTORE_DB`), because a pane inherits the launcher's environment and not the caller's — without it fs starts an agent that claims in a different store. It carries the document the task implements with the criteria it covers, and every declared check; a reviewer also gets the goal of the work it judges, the commit under review, the diff that commit is read against, and the previous round's verdict verbatim. Both roles get the round's ending.
- **Harness → fs: runtime status.** A harness that can observe process lifecycle reports it as `fs.event` with `role=runtime`. A harness that cannot leaves it absent, and absence reads as `unknown` — never as alive.
- **fs → reviewer.** The review input is assembled from rows — the goal, the document and the criteria it covers, the commit the developer finished, the diff from the round's base (the oldest claim's `base` on round one; the previous round's `dev-done` digest after it), and the previous verdict as the developer left it — a fixed field list, not a transcript. Independence is a data shape, not an instruction.
- **The next step is derived, never recited.** `fs plan` answers, per open task, one command or one reason to wait. It is read-only: it writes nothing, starts nothing, and a caller runs the command and asks again — two steps from one read is a step taken on facts that have moved. Its precedence is fixed and first-match wins, so a task has exactly one step: reported done (and its review's verdict) before a live pane, before a live claim, before a dispatch; on a review, an unrecorded tree before an answered round, and the three answers at the tree before the close the gate owns. Every branch reads dated, typed facts — a claim and its liveness, a `dev-done` digest, a review task, the three answers, a launch row, the launcher's pane list — and none reads a report's prose, which is where "dev-done" and "nothing" read alike. The close is named, never predicted: the plan points at `fs done`, so the plan and the gate cannot disagree. A failed review question ends a round as surely as a verdict does, because the close refuses until all three pass. A `needs-fix` step carries no fs command, because no verb is due: the developer fixes the code and commits it before anything runs, and its reason says exactly that rather than leaving an empty command to be read as a wait. The command that follows is the `dev-done` report, and the plan does not print it with a placeholder digest — a command the plan cannot derive in full is not printed at all, because a command that is not runnable verbatim invites a reader to fill it in from memory. A verdict or a refusal answers the tree it was written about, so a newer `dev-done` retires it: an older word read as current makes the developer wait on the review while the review waits on a fix that was made, and a round with two waiting steps is a round with none. A combination no branch names is reported as `unnamed` with its facts, and a missing or dead directory as `needs-path`, because a plan that guesses is a second opinion about the protocol. It answers for the work in front of the reader, not for the board: a session's binding first, then the directory the reader stands in — the innermost project whose recorded path contains it, compared by path separator so a name is not a parent — and `--all`, or a directory no project claims, is the whole board. `dispatch` puts the session it minted into the pane's environment, so the bare verb answers in a pane fs started without the agent repeating an identifier it could not learn. It exists because the loop it describes went un-run for four days: a numbered prompt is a procedure a reader must remember, and a derivation from rows is one they cannot forget.
- **fs → user.** JSON envelopes over `fs:` rows only. Aggregate queries cross projects; an agent's query is limited to its bound project.

## R4 Failure modes
- **memstore unavailable, slow, or wrong** — exit non-zero, no claim, no status change, no completion. No queue, no cache, no fallback store. Fail-closed everywhere.
- **Ambiguous write** (timeout after send) — re-attempt the same key: `ErrDuplicateOrigin` means it landed, which is all fs needs to know. No read-back verb, no blind retry of a different key.
- **Two claimers** — serialised inside `Put`; exactly one key inserts. The loser retries with a higher round and then loses the task on liveness, not on luck.
- **Holder dies** — its rows stop being newer than the TTL, so the task frees itself. The task stays incomplete, and the dead session's later writes are refused because its claim is no longer live.
- **Session identity reused** — refused at step 1, permanently, by `fs.bind`.
- **Session with no launch row** — refused at step 0, before the bind, naming the session: a session started outside dispatch cannot hold work.
- **Reviewer cannot build in a detached worktree** — the review worktree runs only the declared checks. A task whose checks need a full build must declare that cost; the reviewer gets no cache.
- **One failure that would wreck the design** — two live claims on one task, or a write from a session that holds none. Either destroys the only property the rebuild provides.

## R5 Scale assumptions
- **Tasks:** 10,000 per project as the sizing case; one project active at a time normally.
- **Agents:** 5–20 concurrent sessions on one machine.
- **Writes:** two rows per claim, plus one `fs.event` per report. At a 30 s report interval that is ~2,880 rows/agent/day — order 10 MB/day for 20 agents. Acceptable for a working period, not indefinitely; compaction is memstore's call and fs must not prune shared rows.
- **Reads:** every read is a scope listing (`Recent`) plus an in-process filter — measured 0.49 s at 60k rows through the CLI, roughly 0.3 s library-side. Linear, so it is a known ceiling rather than a design assumption. **Revisit trigger:** a measured status query above 0.3 s p95, at which point a filtered listing is justified — by measurement, not by anticipation.
- **Derived state costs nothing to keep consistent** because none is persisted: a longer history costs read latency, not a store to repair.

## R6 What fs deliberately does not do
- No cap, lease coordinator, dispatch brief or close evidence line.
- No process supervision: no retries, no restart-on-crash, no supervision loop, no fallback launcher, no lifecycle management beyond one round, no second agent per task. fs starts one agent when an initiator asks, records it, and closes what it recorded.
- No UI, no TUI, no server, no accounts.
- No import, migration, archival or re-entry of `~/.fs/store.db`.
- No repair or relabel pass over existing `fs.event` rows. A completion refusal written before the `refused` state existed keeps its old `fail` shape; the docs name the shape to read as a refusal rather than a migration rewriting shared rows.
- No copying of project state or history out of memstore.
- No new memstore API. If the claim protocol ever appears to need one, the first question is whether the protocol is wrong.
- No spec parser. fs reads a document once, at write, to refuse a path that is missing, relative or unfrozen. It does not parse criteria; the reviewer proves the ones the task named.
- Nine verbs total: `add`, `claim`, `report`, `done`, `dispatch`, `path`, `reap`, `plan`, `status`.

## R7 Structure — layers, tree, and the delete list
- **Folded deliberately.** The architecture rung (layers, repo tree, cross-cutting) lives here rather than in a third document: the rebuild is one product, and a reader who needs three pages to learn it will read one. `fs-rebuild.md` is the contract; this page is the whole structure.
- **Layers, one direction — `cmd → coord → memory → memstore`, with `cmd → launch` beside it:**

| layer | owns | refuses |
|---|---|---|
| `cmd/` | flags, JSON envelope, exit codes; constructs the one launcher | any policy or record knowledge |
| `internal/coord/` | task shape, the claim protocol, the completion gate, status derivation, what to start and when a round is over | importing memstore or the launcher |
| `internal/launch/` | the one launcher: herdr panes, agent status, closing a pane | deciding anything |
| `internal/memory/` | the only importer of memstore: scope guard, key construction, liveness arithmetic | knowing what a task is |
| `internal/logging/` | diagnostics | gating anything |

- **Why this seam.** The claim protocol is correct only if both racers build the same key. Key construction exists in exactly one package, so there is one place to read and one place to break. A test fails if any package outside `internal/memory` imports the memstore module. The launcher seam is the same argument pointed the other way: `coord` names what to start and why a round is over, `launch` is the only code that starts anything, and a test fails if `coord` imports it — a gate that could start a process is a refusal with a side effect.
- **The tree:**

```text
fs/                        this repository — the tool, not a consumer of it
  cmd/            main.go, output.go            flags → coord → JSON; no policy
  internal/coord/ task.go claim.go gate.go status.go launch.go path.go worktree.go
  internal/launch/ herdr.go                     the only place a process is started
  internal/memory/ store.go keys.go scope.go liveness.go   the only memstore importer
  internal/logging/ logging.go                 unchanged, reused as-is
  vendor/         committed; the build is hermetic and offline
```
- **The surface — one writer, one closer, one reader.** Nineteen names carry the whole tool. The nine operations are irreducible: every pair of them is separated by an invariant, and merging any pair loses one — `plan` is irreducible in the other direction, because it is the one verb that owns no rule and must keep none: it derives from the rows `status` reads, in the order the protocol runs. Everything else folds, because the names were one concept split for no reason — six writers become one, two readers become one, and seven of the eight folds cost nothing.

```text
ops      Add · Claim · Report · Done · Dispatch · Reap · SetPath · Plan · Status
append   Store · Append · Retire · Rows   one handle, one writer, one closer, one reader
derive   Index                            five answers, from rows alone
world    Launcher · Worktree              the only side effects
codec    Key                              typed constructors
guards   Scope · Validate                 one direction in, one shape out
```

- **The three things the fold must not lose.**
  - *Derive the kind, never the key.* `Append` may read the kind from the key's prefix; it may never build the key. The claim's key is the barrier, and two racers formatting it differently would end the arbitration `ErrDuplicateOrigin` performs. `ClaimKey(tid, round int)` stays typed.
  - *A generic writer cannot check the shape it writes.* The per-kind payload table moves into the codec with it: a claim's payload names its session, a launch's names its pane and its directory, and a write that does not match its kind is refused before it lands.
  - *`Rows("")` is the one sentinel.* "Every project" is spelled as an empty scope, so the scope guard reads `scope == "" || Project(scope)` in one expression. That branch is the only place a foreign scope could be admitted, and admitting one is the single thing the guard exists to prevent.
- **`Append`, not `Put`.** memstore's own `Put` takes a `*Memory` and lives behind the scope guard; the wrapper is named for what it does — appends one row, and can never update one. Two functions called `Put` in one page is a reader's trap.
- **Consumers live elsewhere.** `skills/flagship/SKILL.md` in the skills repo teaches a user and an agent to drive the verbs; it is a consumer of this tool and owns no code here. A change to a verb breaks that page, so it is named as a referrer rather than merged in.
- **Deleted in the same change** — `internal/command`, `internal/dispatch`, `internal/engine`, `internal/query`, `internal/registry`, `internal/store` (~6,100 non-test lines). Not deprecated, not kept behind a flag: a reader who finds a cap, a dispatch brief or a second store in the tree is right to believe in it, and the previous two rounds of work were spent deleting exactly such dead paths.
- **Three load-bearing decisions:**
  - *Replace in place, delete the old layers in one change.* Constraint: two authorities is the defect being removed. Rejected: a `--legacy` flag or a second binary — same defect with more syntax.
  - *memstore as a vendored dependency, never a copy.* Constraint: fs is a client, and a fork makes it an owner that drifts. Rejected: folding memstore's store package into fs.
  - *Two layers, one seam.* Constraint: the correctness argument is about keys, not about files. Rejected: a single package — it would put scope-building and task semantics in one file, where neither can be tested alone.
- **Dependency cost, measured:** memstore requires `modernc.org/sqlite v1.60.1` and Go 1.27; fs already pins both. Adding it is an addition, not an upgrade, so the driver risk that stalled the last attempt does not exist here.
- **Cross-cutting conventions (one line each, so a new component obeys without a manual):**
  - *Errors:* `{"ok":false,"error":"…"}` with exit 1; a malformed command line exits 2; every failure path is fail-closed.
  - *Logging:* `internal/logging` is reused unchanged, writes ids and counts only, never task text, and never gates a decision.
  - *Scope and keys:* the `fs:` scope prefix and the `session:`/`claim:`/`ev:`/`task:`/`launch:`/`path:` key prefixes are constants in `internal/memory`; nothing else formats one.
  - *Time:* read through one function in `internal/memory`, against the single host clock.
  - *Tests:* the barrier test and the "no read-then-write" test sit beside the claim protocol, because that is the invariant they defend.
  - *Legacy data:* no code path references `~/.fs/store.db`. Its absence is enforced by the delete list, not by discipline.

Last reviewed: 2026-10-31 · system design
