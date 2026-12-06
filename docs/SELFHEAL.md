# Self-heal watcher

A failure goes to a repair step before it reaches the owner on WhatsApp.
Only a critical failure, or one repair could not fix, asks the owner.

**Status:** the log, the escalation criteria (`selfheal` in
[CONFIGURATION.md](CONFIGURATION.md#selfheal)), the classifier, the
backoff, `GET /api/selfheal` and the repair of **scheduled runs** exist
(`internal/selfheal`, `internal/app/selfheal_runtime.go`). The other
repair of **red CI** (below) exist; the other repairs (stuck thread, node
offline) come in later pull requests. The mode defaults to `on` (owner decision); `log`
records what repair would do and changes nothing, `off` does nothing.

## Failure events and where each is detected

| Source | Detected in | Today's notice |
| --- | --- | --- |
| `scheduled_run` | `agents.finished` / `ended` in `internal/app/schedule_runtime.go`, where a run gets status `failed` | `ScheduleFailedNotice` to the agent's chat |
| `thread_stall` | the FrIDE thread poller (`internal/app/fride_*`): no progress for a set time | FrIDE notices (`internal/outbound/messages.go`) |
| `ci_red` | the GitHub poller for the owner's PRs | CI notices |
| `node_offline` | the nodes registry's heartbeat (`internal/nodes`) and `fride_failover.go` | `FrideFailoverNotice`, `NodeTailscaleOnNotice` |
| `login_expired` | the connection checks (Google, GitHub, Claude token, `doctor`) | connection notices |

Each detector builds a `Record` with `Action: "failure"` and asks
`selfheal.Decide`; the notice is sent only when the answer is `Off` or
`Escalate`.

A `scheduled_run` detector also reads `sched.Run.ToolSignal()`: how many
of the run's tool calls failed and the last tool that failed (the run's
`tool_errors`, `last_failed_tool`, #858). It joins the failure's text, so
a run that failed on a 403 from `gh` reads as that, not as "no result".

## Doctor (hourly backstop)

Checks what the event-driven watcher cannot see, every
`doctor_interval_minutes` (default 60), from the scheduler's tick, in
mode `log` or `on`. Each finding is one `failure` record (source
`doctor`, key `doctor:<check>:<subject>`), shown on the dashboard, and
not recorded again for 24 hours.

| Check | Looks at | State |
| --- | --- | --- |
| `node_offline` | approved nodes not heard from for `doctor_offline_hours` (3) | wired |
| `queue_stale` | the FrIDE inbox: a thread still queued after `doctor_queue_hours` (6) | wired |
| `stuck_prompt` | a FrIDE tab at a permission prompt too long | check and nudge fix written and tested; **no data source wired yet** |
| `pr_ready` | green CI, the owner asked to merge, still open | check written and tested; **no data source wired yet**; never has a fix |

A finding may carry a fix, but only an action in `selfheal.SafeActions`
(`nudge`, `restart`, `rerun`); anything else is refused and logged. The
doctor **never merges** a pull request, sends a message to another person
or spends money. `log` mode records what a fix would do; only `on` runs
it. No fix is wired to a live system yet: today every finding is a record
on the dashboard.

## Runbook

`<data dir>/selfheal/runbook.json` (version 1; a newer version is never
rewritten) grows by one entry each time a repair succeeds for a new kind of
failure: the failure's **signature** (its source and text with numbers,
ids and paths removed), the action and a line of words on the fix, how many
times it worked. The repair step looks the failure up **first**; today a
hit is a `runbook` record ("known failure: ..."), since the retry engine
that would run the fix is not in yet. What is learned so far: a successful
manual run that resumes an agent the watcher paused (`manual_rerun`).

`selfheal.SuggestAllowlist` proposes a new safe allowlist entry, such as a
read-only `gh` command, as a `suggest_allowlist` record
and a note in `runbook.json`, for you to read. It never changes a
permission.

Escalation to WhatsApp is unchanged: only `Decide`'s critical criteria
(data loss, security, money, messages to others, still broken after
`escalate_after_hours`); everything else stays on the dashboard.

## Repair ladder

Tried in order, the first that fits; each attempt is one log record.

- `scheduled_run` (built): a failed brain run of a schedule is retried
  after a backoff, up to `max_attempts`, and the owner is told only when
  the retries fail, the failure is critical or it lasts past
  `escalate_after_hours`. The retry's message tells the agent to check
  what the failed run did first. A run that already sent something is
  never retried (a retry could send it twice), nor a command run. Only
  runs the schedule started (and their retries) are retried: a manual
  run's failure reaches the owner at once, and a missed, restart-retry or
  FrIDE run is not retried. A retry never starts while the agent is
  paused or `schedules.enabled` is off; it tells the failure instead.
  When the watcher pauses an agent whose failures it kept back, the
  planned retry is dropped and the owner is told once that it was
  paused; only a successful manual run resumes it. A retry waiting while the bridge restarts is
  lost. Next: a
  failure that repeats and reads as a bug: file a GitHub issue so the
  `fix-bugs` scheduled agent takes it.
- `ci_red` (built, `internal/app/selfheal_ci.go`, run by the doctor): in
  each `selfheal.repos` repository (default `fridolin` and `fride`, under
  the GitHub app's owner) the newest run of each pull-request workflow
  that is red has its failed jobs rerun (GitHub's "rerun failed jobs"), up
  to `max_attempts` runs in all; one that stays red gets one issue, for
  the fix-bugs agent. A run older than `escalate_after_hours`, or one a
  newer run replaced, is left alone, and a workflow whose name reads as
  critical (secrets, credentials, ...) is never rerun, only logged as an
  escalation. It uses a token of the GitHub app narrowed to that one
  repository with `actions: write` and `issues: write`, revoked after the
  pass; without the app, or without the app's `actions` permission (the
  "Let FrIDE open pull requests" box), it logs the reason and does
  nothing. In mode `log` it only records what it would do.
- `thread_stall`: restart the stuck agent; then move its task to another
  node (the existing failover).
- `node_offline`: wait (backoff); move the node's tasks (failover).
- `login_expired`: nothing to repair alone: escalate at once (a login
  needs the owner).

## State

An append-only JSON-lines log, `<data dir>/selfheal/selfheal.jsonl`, one
record per failure seen and per attempt: `time`, `key` (one failure,
`source:subject`), `source`, `action`, `outcome` (`ok`, `failed`,
`dry_run`), `detail`. `Decide` reads one failure's records to count
failed attempts and see how long it has lasted. A run that ends well
(also with NOTHING_TO_REPORT) resolves its failure. The doctor prunes
the records older than `keep_days`.

## Escalation

`Decide` answers `Escalate` when:

1. the description falls in a `critical` class (`data_loss`, `security`,
   `money`, `outbound`; keyword match, deliberately broad: a false alarm
   asks the owner, a miss repairs what should have been asked);
2. `max_attempts` repairs failed;
3. the failure is older than `escalate_after_hours`.

Otherwise it answers `Wait` while backing off (`backoff_seconds`, doubled
per failed attempt, capped at `backoff_max_minutes`), else `Repair`.

## Safety limits

- Bounded: `max_attempts`, backoff, the time limit.
- `selfheal.Protected` refuses any path that is or lies under `bridge.db*`,
  `.fridolin`, `vault`, `.env` or a folder or file whose name contains
  `secrets` (any case); repair actions check it before touching a file.
- No repair sends a message to another person or spends money: those
  classes are critical, so they are never repaired alone.
- Every attempt is logged, and so is what `log` mode would have done.

## Dashboard

`GET /api/selfheal` returns the `mode` and the newest 200 records. The
scheduled-runs dashboard (parallel task `scheduled-runs-dashboard`) was
not on `main` when this was written; its view should list these records
beside the runs, keyed by `source: "scheduled_run"` and
`key = scheduled_run:<brain>/<agent>`. No page of its own yet.

## Open questions for the owner

See the pull request description; recommended answers are there.
