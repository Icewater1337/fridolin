# The script API

The bridge's HTTP server (`http_listen`, default `127.0.0.1:8765`) has five
endpoints for programs on this computer: `GET /health`, `GET /ready`,
`POST /send`, `POST /ingest` and `POST /otp/take`. This page is their contract; tests pin
every part of it (`cmd/fridolin/server_test.go`, `cmd/fridolin/script_contract_test.go`). The JSON
of `/send`, `/ingest` and `/otp/take` has schemas, which the tests check every answer,
and every request the bridge takes, against:
[`send-request`](schemas/send-request.schema.json),
[`send-response`](schemas/send-response.schema.json),
[`ingest-request`](schemas/ingest-request.schema.json),
[`ingest-response`](schemas/ingest-response.schema.json),
[`otp-take-request`](schemas/otp-take-request.schema.json) and
[`otp-take-response`](schemas/otp-take-response.schema.json). Keys are added
to them, never renamed or removed. The response schemas describe exactly
the answers this version gives, and refuse any other key, which keeps
them to the code: a client that checks answers against them should let
unknown keys through, since later versions add them. The dashboard's own
API under `/api/` is not a contract and changes with the dashboard.

All of them answer on loopback only; `/otp/take` is not served on the
core's tailnet node at all. They refuse a request whose `Host` is not
the bridge's address (`421`, which stops DNS rebinding) and a write that a
web page in your browser sent for another site (`403`, from the `Origin` or
`Sec-Fetch-Site` header); those two answer in plain text. Programs such as
curl, Python or Node send neither header and pass.

## Who may call

Brains run on this computer too, and can reach the API with curl. So
`/send` and `/ingest` ask who is calling, from an `Authorization: Bearer
<token>` header (the scheme in any case, as HTTP allows):

| Token | Who | `/send` | `/ingest` |
| --- | --- | --- | --- |
| `<data_dir>/scripts.token` | your own scripts | any chat | any brain |
| the run's token, in the file `$FRIDOLIN_BRAIN_TOKEN_FILE` names | that brain, while the run lasts | its own chats | only itself |
| none | anyone on this computer | the allowed chats, while `script_api.tokenless_send` is on | refused |

- The bridge makes `scripts.token` on its first start. It is readable only
  by your user, and the macOS sandbox denies it to brains, like the rest of
  the data dir. On Linux, or with the sandbox off, a brain can read it.
- Every brain run gets `FRIDOLIN_API`, the API's address, and
  `FRIDOLIN_BRAIN_TOKEN_FILE`, a file with a token for that run: the
  token of the [brain API](CONFIGURATION.md#http_listen-restart), which
  stops working when the run ends. The macOS sandbox lets only that brain
  read the file. The token is not in the run's environment, since macOS
  shows a process's environment to every program of the same user, other
  brains included. A brain's own chats are its reply chat and the allowed
  chats that route to it: the groups it claims, for the fallback brain
  ([`routing.default`](BRAINS.md#brainjson)) also the allowed groups no
  brain claims, and, for the brain that gets DMs, the allowed numbers.
- Without a token, `/send` reaches only the chats `allowed_numbers` and
  `allowed_groups` name, and only while
  [`script_api.tokenless_send`](CONFIGURATION.md#script_apitokenless_send)
  is on, so scripts written before tokens keep working. A brain could use it
  to message chats that are not its own, which is why new configs turn it
  off.
- A token the bridge did not give out, one of a run that is over, or one
  of a brain that was removed, is refused with `401`; it never falls back
  to calling without one.

```bash
curl -X POST http://127.0.0.1:8765/send \
  -H "Authorization: Bearer $(cat ~/.fridolin/scripts.token)" \
  -H 'Content-Type: application/json' \
  -d '{"jid":"120363000000000000@g.us","text":"Deploy finished ✅"}'
```

## `GET /health`

`200`, body `ok` and a newline. Nothing else is checked: it says the bridge
is up and serving, paired or not.

## `GET /ready`

Whether `/send` can deliver: `200` once WhatsApp is connected (or in dev
mode), `503` otherwise, both with

```json
{"ready": true, "whatsapp": "connected", "version": "…", "started_at": "…"}
```

`whatsapp` is the connection state (`pairing`, `qr-expired`, `connecting`,
`connected`, `disconnected`, `logged-out`, `replaced`, `outdated`,
`banned`, `failed`, `disabled` in dev mode), so a script can tell a bridge
that still needs pairing from one that was logged out.

## `POST /send`

Sends a WhatsApp message.

```json
{"jid": "120363000000000000@g.us", "text": "Deploy finished ✅"}
```

- `jid`: the chat. A phone-number chat (`…@s.whatsapp.net`), a LID chat
  (`…@lid`) or a group (`…@g.us`), with something before the `@`, or a
  phone number with the country code, written any way
  (`"+1 555 123 4567"`), for the direct chat with it. A device part
  (`…:12@s.whatsapp.net`) is dropped, and a LID chat goes to the person's
  number when WhatsApp has told the bridge which it is.
- `text`: sent as it is, split into numbered parts when it is longer than
  `max_chunk_size`. A `[POLL]` block is not turned into a poll here.
- `alert` (optional, default `false`): see below.

**A brain writing to the owner.** A message a brain's run sends (its run
token) to the owner's own direct chat is news nobody asked for: when that
brain's `notifications` is `app`, the default, it goes to the Updates tab
of the [Fridolin app](APP.md#updates) instead of WhatsApp, and the answer
is `{"status": "sent", "updates": true}`. `"alert": true` marks something
the owner must hear now: it is pushed to the app, and also sent to
WhatsApp while no browser subscribed to the app's pushes. A message that
asks for a one-time code, what the scripts token or no token sends, and
anything for another chat go to WhatsApp as before.

The message is appended to the history of the brain that owns the chat,
under the chat's JID whatever form `jid` had, so the brain knows what went
out in its chat; a code request sent this way arms the OTP guard in that
chat for ten minutes (see
[`otp_guard`](CONFIGURATION.md#otp_guard-and-otp_markers)). The line is
marked with how it came in (`"via"`: `"script"`, `"brain"` or `"api"` for no
token), and the brain's chat history shows it as sent by a script or the
brain that sent it, not as the brain's own words.

| Status | Body | When |
| --- | --- | --- |
| `200` | `{"status": "sent"}` | Every part went out (or, with `"updates": true`, it went to the app's Updates). A message that asks for a one-time code the OTP guard would catch (`otp_guard` on, one of `otp_markers` in `text`, a brain that answers the chat) also gets `"otp_request"`, an id that the [hand-off of the code](CONFIGURATION.md#otp_guard-and-otp_markers) repeats in its `request`. |
| `400` | `{"error": …}` | The body is not JSON, `jid` or `text` is missing or blank, `jid` is not a chat, or it is a Status, broadcast list or channel (`…@broadcast`, `…@newsletter`), which the bridge never posts to. |
| `401` | `{"error": …}` | No token while `script_api.tokenless_send` is off, or a token the bridge did not give out. |
| `403` | `{"error": …}` | The caller may not send to that chat (see [Who may call](#who-may-call)). |
| `503` | `{"error": …}` | WhatsApp is not connected or not paired. Try again later. |
| `500` | `{"error": …}` | Any other send failure. |

When a long message fails part of the way, the parts that went out are in
the chat and in the history, and the error says how many of them there were.
`/send` does not try again: the script decides. Brains' own replies go
through an outbox in `bridge.db` instead, which keeps trying for an hour.

## `POST /ingest`

Hands a brain files that arrived some other way (a web upload, a recorder
sync), as if they were sent in its chat. Off until
[`ingest.enabled`](CONFIGURATION.md#ingestenabled) is on.

```json
{"brain": "personal", "paths": ["/Users/you/.fridolin/media/scan.pdf"], "text": "File this", "sender": "upload"}
```

- `brain`: the brain that handles it. `scope`, its old name, is refused
  with `400` unless it is empty, so a script that still sends it learns
  the name to use. A brain calling with its run's token may leave it out.
- `paths`: files already written at the top of the media directory
  (`<data_dir>/media` by default), or already in the named brain's own
  inbox (`media/<brain id>/`); the brain takes them into its inbox. A file
  in any other folder of the media directory is refused, since those hold
  files for brains (see
  [`ingest.enabled`](CONFIGURATION.md#ingestenabled)). Each must be an
  absolute path to a regular file there, also after symlinks are resolved.
  A brain calling with its run's token hands in only files in its own
  inbox: it cannot write the top of the media directory, so a file there
  is one a script left for some brain. A symlink in its inbox counts only
  when it leads to a file in that inbox; one that leads out is refused
  without being followed, with the same answer as a file that is not
  there.
- `text`: the message that goes with them; without one the brain is told
  "New files were uploaded." `paths` or `text` must be given.
- `sender`: who the brain is told it is from. Default `upload`.

The brain answers in its reply chat (`reply_chat`, or the default
[BRAINS.md](BRAINS.md) describes), even when that chat belongs to another
brain. The request returns at once; the run happens afterwards.

| Status | Body | When |
| --- | --- | --- |
| `202` | `{"status": "accepted", "jid": …}` | Queued; `jid` is the chat the answer goes to. |
| `400` | `{"error": …}` | The body is not JSON, it has a non-empty `scope`, nothing to hand over, an unknown brain, a path outside the media directory, in another folder of it or not a regular file, or a brain with no chat to answer in. |
| `401` | `{"error": …}` | No token, or one the bridge did not give out. |
| `403` | `{"error": …}` | A brain named another brain. |
| `404` | `{"error": …}` | `ingest.enabled` is off. |

## `POST /otp/take`

Hands a script the one-time code the OTP guard caught for its request,
once (see [`otp_guard`](CONFIGURATION.md#otp_guard-and-otp_markers)). A
script that asked for a code through `/send` and got an `otp_request` id
polls this until the code is there:

```json
{"request": "9f3c2a71d04b6e58"}
```

- `request`: the `otp_request` id `/send` answered with, 16 hex digits.

Only the scripts token takes a code. A brain's run token is refused,
since brains never see codes, and so is a call without a token, whatever
`script_api.tokenless_send` says. The answer holds the hand-off with the
keys of `otp/<brain>.json`, and the code is gone from the bridge with it:
a second call for the same request gets `404`. This works the same when
the core runs in a container, whose data folder the computer's scripts
cannot read.

| Status | Body | When |
| --- | --- | --- |
| `200` | `{"brain", "chat", "sender", "code", "typed", "received", "received_unix_ms", "request", "requested_unix_ms", "expires_unix_ms"}` | The code that answers the request. It is deleted as it is handed over. |
| `400` | `{"error": …}` | The body is not JSON, or `request` is missing or not such an id. |
| `401` | `{"error": …}` | No token, or one the bridge did not give out. |
| `403` | `{"error": …}` | A brain's run token. |
| `404` | `{"error": "no code for this request"}` | No code waits for the request: the id is unknown, the code has not come yet, it expired (ten minutes after it came) or it was taken already. Poll again until your own timeout. |
| `500` | `{"error": …}` | The bridge could not read or delete the hand-off. |

```bash
curl -s -X POST http://127.0.0.1:8765/otp/take \
  -H "Authorization: Bearer $(cat ~/.fridolin/scripts.token)" \
  -H 'Content-Type: application/json' -d '{"request":"9f3c2a71d04b6e58"}'
```

## The run's MCP server: `GET /brain/mcp/tools`, `POST /brain/mcp/call`

Every run of Claude Code (and of Codex) is started with an MCP server of
the bridge's own, `fridolin mcp --run <run id>`, which the CLI runs over
stdio from the run's `--mcp-config` file in `run-tokens/<brain>/` (Codex:
`-c mcp_servers.fridolin.*`). That server knows no tools itself: it asks
the bridge on these two routes, with the run's token from
`FRIDOLIN_BRAIN_TOKEN_FILE` and the run id in an `X-Fridolin-Run` header,
which must be the token's run. The bridge decides from the token which
brain, run and chat is asking, and from that brain's approved
`brain.json` which tools the run gets ([BRAINS.md](BRAINS.md#the-core-brain-and-its-grants)):
nothing the model sends can change that. The scripts token is refused
here, since it is no run's.

`GET /brain/mcp/tools` answers `{"tools": [...]}`, each as MCP's
`tools/list` has it (`name`, `description`, `inputSchema`).
`POST /brain/mcp/call` takes `{"name": "<tool>", "arguments": {…}}` and
answers as MCP's `tools/call` does: `{"content": [{"type": "text",
"text": …}], "isError": …}`, `isError` for a tool that ran and failed.
A `delegate` call waits for the sub-brain's answer, up to its
`timeout_seconds`, and may hand over the owner's approval of the task's
step as `approval_id` (docs/BRAINS.md, "You are asked once"); `request_approval`, `ask_user` and `check_approval`
wait for the owner's answer up to their `wait_seconds` (at most 600), then
answer `pending` with the approval's id. Every call is a `tool_call` line
of the audit log, its arguments left out.

A brain with a [live session](BRAINS.md#live-session) also uses three routes
with the session's token: `GET /brain/live/next?wait=SECONDS` (at most 60)
answers the next message for the session as `{"content": "…", "meta": {…}}`,
or `204` when none came in time (`fridolin mcp --live` passes it on as a
channel notification), and `POST /brain/live/turn-end` takes
`{"text": "…", "turn": "…"}`, the last text of the turn the session finished
and the `turn` meta of the last message its model read (its Stop hook,
`fridolin live-turn-end`); the text answers a message only with that message's
`turn`, and otherwise goes to the chat as what the session said after its turn.
From its StopFailure hook the body also has `"error": "…"`, the API error
the turn ended on (`server_error`, `rate_limit`, `unknown`, …): the turn
then failed, and the bridge asks the session once more. `"beats": true` says
that the `fridolin` which posts it has `live-beat` too: `POST /brain/live/beat`
takes `{"event": "…", "tool": "…", "ids": ["…"], "agent": "…"}`, what the
session just began or ended, from its UserPromptSubmit, PreToolUse,
PostToolBatch and PreCompact hooks (the tool, the ids of the tool calls and the
subagent, where there are any), which is how the bridge notices a call to
Claude that hangs.
All answer `404` for a token that is no live
session's.

| Status | When |
| --- | --- |
| `200` | The tools, or the call's result (which can be a failure the model reads). |
| `400` | The body is not `{"name": …, "arguments": …}`. |
| `401` | No token, or not a token of a run in progress. |
| `404` | The run has no tool of that name: one it is not granted is as absent as one that does not exist. |
| `412` | `X-Fridolin-Run` names another run than the token's. |

These two are not a contract for scripts: they serve `fridolin mcp`, and
change with it.

With the [vault](VAULT.md) running, every run also gets `vault_ls`,
`vault_get`, `vault_put` and `vault_search`, scoped to its brain's vault
paths and, for a core run, those of the brains it is granted `files`; a
path outside them is answered as a failed call the model reads, not with
an HTTP error.

A run whose brain may use Fridolin's [connections](CONNECTIONS.md#brains)
(`connections.<id>.brains`, while the connection has a key) also gets
`openai_transcribe`, `elevenlabs_transcribe`, `elevenlabs_speak` and
`elevenlabs_voices`. A recording goes by its path; speech is written into
the run's temp folder. A call the bridge refuses (no budget left, a model
the provider does not know) is a failed call the model reads.

A run that answers someone in a WhatsApp chat also gets `reply_file`,
which sends a file of its brain's into that chat ([BRAINS.md](BRAINS.md#sending-files)).

## The connections' dashboard routes

The Integrations page's OpenAI and ElevenLabs cards use these, guarded
like the rest of `/api/` (not a contract either). `{id}` is `openai` or
`elevenlabs`; another is `404`. No answer ever holds a key.

| Route | Does |
| --- | --- |
| `GET /api/connections` | `{"month", "connections", "modules", "usage"}`: each connection with `configured`, `key_hint` (the key's last four characters), OpenAI's `organization` and `project` or ElevenLabs' `voice`, its `ops`, `brains` and `brain_monthly_usd`; what the live site's modules declare; this month's usage per caller with its `limit_usd`; ETag-cached |
| `PUT /api/connections/{id}` | `{"api_key", "organization", "project"}` (OpenAI) or `{"api_key"}`: saves the key, 8 to 512 characters; a blank one keeps the key there is, and a first save without one is `400`; answers the connection |
| `DELETE /api/connections/{id}` | deletes the key; usage and settings stay; `204` |
| `PUT /api/connections/{id}/brains` | `{"brains", "brain_monthly_usd", "voice"}` (`voice` ElevenLabs' only): writes `connections.<id>` in `config.json`; a brain that is not running and not listed yet is `400`; answers the connection |
| `POST /api/connections/{id}/check` | asks the provider whether the key works: `{"ok": true, "detail"}` or `{"ok": false, "error"}` |

## The vault's dashboard routes

`fridolin vault` and the dashboard's Vault page use these, with the
dashboard token or session like the rest of `/api/` (not a contract
either):

| Route | Does |
| --- | --- |
| `GET /api/vault/status` | the vault's state, numbers, last upload, snapshots, checks, Drive copy, Litestream, last restore drill (and `drill_waits`, what a due one waits for), the cold files' second copy (`second`), the last test that fetched some back (`last_fetch_test`), the brain folders' files that are in the cloud alone (`moved`: `files`, `bytes` and the `last` round, [DISK.md](DISK.md#moving-files-to-the-cloud)) and the latest 50 evictions, and `targets`, the node targets (left out while there are none); ETag-cached |
| `POST /api/vault/sync`, `/evict`, `/rebuild`, `/restore-drill` | start that job: `202 {"status": "started"}`, or `409` while another job runs and `412` while the vault is off or not running |
| `POST /api/vault/snapshot` | a snapshot now, `{"kind": "nightly"}` (default) or `"hourly"`; `202` |
| `POST /api/vault/check` | `restic check` now, `{"read_data_subset": "5%"}` to read data too; `202` |
| `POST /api/vault/prune/allow` | lift a deletion hold: pruning goes on; `200` |
| `POST /api/vault/targets` | add a node target, `{"name", "node", "folder", "nightly_at", "hourly", "include_data_dir", "retention", "check_days", "read_data_days", "window_hours"}` as in [`vault.targets`](CONFIGURATION.md#vault): the node must be online with backups approved; the folder is approved on it and made; answers `{"target": …}` as the status lists it |
| `PUT /api/vault/targets/{name}` | change a target's schedule, retention and data-dir setting (its node and folder stay) |
| `DELETE /api/vault/targets/{name}` | remove it and withdraw its folder on the node; the repository stays there |
| `POST /api/vault/targets/{name}/snapshot`, `/check`, `/restore-drill` | start that job on the target (bodies as for the vault's own); `202`, `409` while the target runs another |
| `POST /api/vault/targets/{name}/prune/allow` | lift the target's deletion hold |
| `POST /api/vault/get` | `{"path": "<vault path>", "allow_over_budget": false}`: bring the file back and answer `{"path": "<absolute path>"}`; `404` for a path the vault does not hold, `412` when it would take the hot tier over its budget |
| `POST /api/vault/forget` | `{"prefix": "brains-folders/Personal"}`: start the job that forgets a folder below the data dir the vault no longer keeps, its rows and cold copies, leaving files on disk ([VAULT.md](VAULT.md#forgetting-a-folder)); a full path deletes the copies of the files moved from there ([DISK.md](DISK.md#moving-files-to-the-cloud)), `404` when there are none; `202`, `422` for a folder the vault keeps or a path that is not clean, `409` while another job runs |

## The policy's dashboard routes

Like the rest of `/api/`, these serve the dashboard (its token or session,
and for writes its header and JSON) and are not a contract; they are
listed here because they decide what runs may do
([BRAINS.md](BRAINS.md#skills-risk-and-approvals)).

| Route | What |
| --- | --- |
| `GET /api/policy` | the lockdown (`lockdown`, `lockdown_by`, `lockdown_since`), the limits, and how many approvals and questions wait |
| `POST /api/policy/lockdown` | `{"on": true}` locks down, `{"on": false}` unlocks, as the dashboard |
| `GET /api/approvals` | `{"pending": [...], "history": [...]}`: what runs asked, waiting oldest first, decided newest first (100) |
| `POST /api/approvals/{id}` | `{"decision": "approve" \| "deny"}`, which counts as the owner's vote; `409` once it is decided |
| `GET /api/threads?limit=` | the runs of the audit log grouped by thread, newest first |
| `GET /api/audit?kind=&brain=&thread=&run=&id=&q=&limit=&months=` | the audit log's lines, newest first, of the last `months` (2) monthly files |
| `GET /api/run-files?brain=&limit=` | the runs whose records hold files they changed ([BRAINS.md](BRAINS.md#what-a-run-changed)), newest first: `run`, `brain`, `started`, `ended`, `summary`, the counts `created`, `changed` and `deleted`, `skipped` when the files were not recorded, `alongside` and `undone` |
| `GET /api/runs/{run}/files` | the run's `record` (its changes, each with `before` and `after`: size, mtime, mode, SHA-256) and the `plan`: what undoing it would do now to each file (`restore`, `trash`, `none` or `conflict`, with `why`); `running` while it runs; `404` for a run without a record |
| `POST /api/runs/{run}/undo` | puts the run back ([BRAINS.md](BRAINS.md#undoing-a-run)) and answers with each file's step, `done`, `to` (where a trashed file went) or `error`; `{"dry_run": true}` only says what it would do; `409` while the run runs, `412` for a run whose files were not recorded |
| `GET /api/brains/{id}/skills` | the brain's skills, each with its frontmatter, `status`, the `hash` of its declared policy and the policy that applies (`effective`) |
| `POST /api/brains/{id}/skills/approve` | `{"path", "hash"}` approves the declared policy if it is still the one with that hash (`409` otherwise) |
| `PUT /api/brains/{id}/skills/policy` | `{"path", "risk", "approve", "vault", "triggers"}` writes them into the file and approves them |
| `POST /api/dev/vote` | dev mode only: `{"poll", "voter", "options"}` votes in a poll the dev chat shows, as a vote from WhatsApp arrives; `{"poll", "voter", "reaction"}` reacts to it with an emoji instead |
| `GET /api/disk` | the disks of the core and its nodes ([DISK.md](DISK.md)): `enabled`, `every_minutes`, `dry_run`, whether a cleanup is `running`, when it last looked (`at`) and per disk (`volumes`) its `name`, `node`, `core` when the core's files lie on it, `total` and `free` bytes, the `limits`, the `level` (`ok`, `low`, `tight`, `critical`) `since` when, when it was `seen`, and what the last cleanup `cleaned` (an item with `cloud` is what a dry run would move to the cloud, not delete) |
| `POST /api/disk/clean` | cleans up every disk now, however full it is, and answers as `GET /api/disk` once it is over (minutes); `{"all": true}` takes every cache that can be made again, `{"dry_run": true}` only reports whatever `disk.dry_run` says; `409` while the disks are being looked at or cleaned up |
| `GET /api/housekeeping` | the housekeeping job ([CONFIGURATION.md](CONFIGURATION.md#housekeeping)): its settings, `next_run`, `running`, the `last` report with its `findings`, `counts` and `summary`, and the processes `asked` about that wait for the owner; ETag-cached |
| `GET /api/selfheal` | the self-heal watcher's log ([SELFHEAL.md](SELFHEAL.md)): its `mode` and the newest 200 `records` of failures and repair attempts, newest first; ETag-cached |
| `POST /api/housekeeping/run` | runs the job now and answers with its report once it is over; `{"dry_run": true}` only reports whatever `housekeeping.dry_run` says; `409` while a run is under way |
| `GET /api/schedules` | the scheduled agents of every brain that runs ([BRAINS.md](BRAINS.md#scheduled-agents)): each with its `schedule` (its `brain.json` entry), `kind`, `task`, `report`, `chat`, `enabled`, `paused`, `running`, `next`, `last_run` and a `problem` that keeps it from running; the `reminders` (standing intents with a time); the built-in `templates`; and `enabled` (`schedules.enabled`); ETag-cached |
| `POST /api/schedules/{brain}/{name}/run` | runs the agent now and answers with the run as it starts; `{"trigger": "cli"}` marks it as the CLI's; `409` while its last run goes on |
| `POST /api/schedules/{brain}/{name}/pause`, `.../resume` | keeps it from running on its schedule, or lets it again: `{"paused", "changed"}` |
| `GET /api/schedules/{brain}/{name}/runs?limit=` | its runs, newest first (50, at most 1000), the one in progress included: `id`, `trigger`, `by`, `started`, `ended`, `duration_ms`, `status` (`running`, `ok`, `nothing`, `gated`, `failed`, `stopped`, `dropped`, `refused`, `skipped`, `interrupted`), `result`, `error`, `sent`, `sent_to`, `cost_usd`, `input_tokens`, `output_tokens`, `exit_code`, `node`, `log_bytes`, `rev` (the revision of the approved agent it started under), `retry_of` (for a `restart-retry` run, the run a restart cut short that it retries), `tool_calls`, `tool_errors`, `tools` (calls and failures by tool name) and `last_failed_tool` (brain runs; absent when nothing was called); ETag-cached |
| `GET /api/schedules/{brain}/{name}/runs/{run}/log` | `{"id", "log", "cut", "running"}`: the run's log, its last 4 MiB; `404` once it aged out |
| `PUT /api/schedules/{brain}/{name}` | the agent's `brain.json` entry, written into `brain.json` and its approved copy, a new agent or in place of the one of that name; `422` for an entry the bridge refuses |
| `DELETE /api/schedules/{brain}/{name}` | takes the agent out of `brain.json` (its history stays until it ages out) |

## The errands' dashboard routes

The Errands page ([BRAINS.md](BRAINS.md#errands)). Like the rest of
`/api/`, these serve the dashboard (its token or session, and for writes
its header and JSON) and are not a contract. Numbers are digits with the
country code, as the Chats page shows `allowed_numbers`; `masked` is one
as the audit log writes it (`+1…67`).

| Route | What |
| --- | --- |
| `GET /api/errands` | `{"errands", "people"}`: every brain's errands, those that have not ended first, then the last 50 ended, newest first, each with `id`, `brain`, `name`, `number`, `masked`, `state` (`asking`, `open`, `done`, `aborted`, `declined`, `expired`, `stopped`), `live`, `sent`, `created`, `deadline`, `closed` and `outcome`; and the `people` Fridolin knows, the latest changed first, with `number`, `masked`, `name`, `brain`, `state` (`known` or `blocked`), `reason` (why blocked), `mode` (`converse` or `forward`), `brief`, `calendar` (the most errands with them may do with the owner's calendar, `""` for what brain.json allows), `warned` (within the month) and `since`; ETag-cached |
| `GET /api/errands/{id}` | one errand as listed, with its `goal`, `brief`, `by_owner`, `days`, `max_messages`, `calendar` (the most it may do with the owner's calendar, `""` for what brain.json and the person allow), its `booking` (`asking`, `booking` or `booked`, with `booking_from` and `booking_to`; absent for none) and its conversation, `lines` (`from`: `you` for Fridolin, `them`, `owner` for what `errand_answer` passed on, or `calendar` for the bridge's word on a booking; `text`; `at`); `404` for none; ETag-cached |
| `POST /api/errands/{id}/stop` | ends an errand that has not ended without a word to the person, as `errand_stop` does; `404` for none, `409` for one that ended |
| `POST /api/errand-contacts/{number}/unblock` | Fridolin hears the person again, as someone it knows whose messages go to you, as `!unblock` does; an `errand` line in the audit log (`by` dashboard, `detail` unblock); `404` for a number nobody blocked, `422` for no number |
| `PUT /api/errand-contacts/{number}` | `{"mode", "brief", "calendar"}`: how Fridolin deals with someone it knows, as `errand_contact` sets it (`mode` `converse` or `forward`, `brief` at most 2000 characters, `calendar` `off`, `offer`, `book_after_yes`, `book` or `""`); answers the person as `people` lists them; an `errand` line in the audit log (`by` dashboard, `detail` contact); `404` for someone it never wrote to, `409` for someone blocked, `422` for another mode, a longer brief or no number |

## Files and the wiki

The Files and Wiki pages' routes (`/api/files/…`, `/api/wiki/…`) and
`GET /files/raw` are listed in [FILES.md](FILES.md#api); like the rest of
`/api/`, they serve the dashboard and are not a contract. An upload
(`POST /api/files/upload`) is the one write whose body is
`multipart/form-data`, of up to 1 GiB, rather than JSON.

## Limits

A request body may be 1 MiB at most; a larger one is refused with `400`.
Reading a request (headers and body) may take 30 seconds, and an idle
connection is closed after two minutes. An upload (`POST
/api/files/upload`, the app's `POST /api/app/attach` and `POST
/api/app/voice`) may take as long as it needs while its bytes keep
arriving; it is cut off after 60 seconds without any.

## Nodes

The fleet's routes are part of the dashboard's API, not this contract,
and are guarded like the rest of it: the dashboard token (`X-Bridge-Token`)
or a signed-in session, and on writes the `X-Bridge-Dashboard: 1` header
and a JSON body. `fridolin nodes` calls them with the token from the data
dir. [NODES.md](NODES.md) describes nodes, pairing and the protocol the
nodes speak on their own port.

| Route | Does |
| --- | --- |
| `GET /api/nodes` | `{"enabled", "listen", "version", "nodes": [...]}`: every node of `nodes/nodes.json` with `device`, `commands`, `declared`, `approved`, `effective`, `online`, `last_seen`, `resources`, `tags`, `version`, `update` (the auto policy and the last update), and `update_to` (the core's version, when the node can be updated to it now) or `update_note` (why it cannot) |
| `POST /api/nodes/join-code` | `{"code", "expires_at", "core", "command", "command_powershell", "native_command", "native_command_powershell", "box_command", "box_command_powershell"}`: a single-use code for 10 minutes, the core's node address (its MagicDNS name on the tailnet) and the lines to paste on the new machine, each for sh and for PowerShell: `native_command*` installs Tailscale and the core's fridolin and joins (container/node.sh, node.ps1), `box_command*` makes a node in a box, `command*` joins a machine that has fridolin; the native and box lines are left out when the core does not know where its scripts are published (a local build); `409` while `nodes.enabled` is off |
| `POST /api/nodes/{id}/approve` | approves the device (first stage) |
| `POST /api/nodes/{id}/approve-commands` | approves what the node declares now (second stage); `409` before the device is approved |
| `POST /api/nodes/{id}/revoke` | revokes it and closes its connection |
| `PUT /api/nodes/{id}/tags` | `{"tags": [...]}` replaces its tags; `422` for a tag that is not lower-case letters, digits and `._:-` |
| `POST /api/nodes/{id}/update` | `{"force"?}` updates the node's fridolin to the core's version in the background and answers `202` `{"id", "to"}`; the node's `update` in `GET /api/nodes` shows how it goes ([NODES.md](NODES.md#updates)); `409` when it cannot start now (not approved, offline, busy without `force`, no build for its platform, lockdown) |
| `PUT /api/nodes/{id}/update-policy` | `{"auto": bool}` turns the node's auto updates on or off |
| `POST /api/nodes/{id}/call` | `{"method", "params"}` calls a capability (`exec`, `fs.list`, `fs.read`, `fs.write`, `host.info`, `notify`, and the `fride.*` methods of [NODES.md](NODES.md#fride)) and answers `{"result": …}`; a refusal is `{"error", "code"}` with `403` (`denied`, `outside-root`), `404`, `400`, `503` (not connected) or `504` |

An unknown node is `404`; one that was revoked cannot be approved again
(`409`).
