# Disk space

Fridolin watches the disks it runs on. When one fills up it first deletes
what can be made again, and asks you about the rest, before programs
start to fail.

## What it watches

Every five minutes the core looks at:

- **its own machine's disk.** In the container the data dir lies on
  Docker's virtual disk, whose free space says nothing about the machine's.
  The brain folders, which are bound in from the machine, show the real one.
- **the disk its data dir is on**, where that is another.
- **each node's disk**, as the node reports it with every heartbeat. The
  node on the core's own machine and the core see the same disk; it is
  listed once, under the node's name.

A disk is at one of four levels, by the space free on it:

| Level | Below | On a disk under 400 GB | What happens |
| --- | --- | --- | --- |
| ok | | | |
| low | 40 GB | 10% | [the first stage](#cleaning-up) of the cleanup, every six hours |
| tight | 20 GB | 5% | the second stage, every hour; a message to you when that was not enough, and a question about large build folders |
| critical | 8 GB | 2% | a message at once, then as for tight, every half hour |

A level gets worse at once. It gets better only with a quarter more free
than its limit, so that a disk around a limit does not go back and forth.
You hear of a disk once per level, again after a day while nothing
changed, and once when it has room again (in the app's Updates only, as is
a cleanup that worked).

The limits, the interval and the dry run are the config's
[`disk`](CONFIGURATION.md#disk).

## Cleaning up

**It starts as a dry run**: with `disk.dry_run` at its default `true`,
Fridolin says what it would delete and deletes nothing. **Check what could
go** on the Overview page, or `fridolin disk clean --all --dry-run`, shows
it now. Set `disk.dry_run` to `false` once the list looks right.

A machine is cleaned up by the node on it, which offers the capability
`disk-clean` for that ([NODES.md](NODES.md)); you approve it once like the
others. The core only says how far to go. What may go is a list in the
node's own code (`internal/diskclean`), and nothing else ever does:

| | First stage (low) | Second stage (tight) |
| --- | --- | --- |
| Go's build cache, also the FrIDE instances' | not used for a day | not used for two hours |
| The core's old Docker images (`fridolin-core`) | all but the newest two and those a container uses | the same |
| Docker's build cache | not used for a day | all of it |
| Homebrew | `brew cleanup` | `brew cleanup --prune=all` |
| staticcheck's, npm's and pip's caches | | not written for two hours |
| uv's cache | | `uv cache prune` |

In the core's data dir, when the disk it is on fills up, the brains' own
temp files go once nothing in them changed for a week, and in the second
stage npm's and pip's caches of the brains.

Not on the list, on purpose: other Docker images and volumes, Go's module
cache, language and speech models, Go's fuzzing corpus, git worktrees, and
anything in a hidden folder but the caches above.

### Large build folders

When a disk is still tight after that, the node looks for large folders of
build output (2 GB and more) in the repositories below your home folder,
and Fridolin asks you about the largest ones, three at most, and no more
than it takes to have room again. A folder counts only when

- it is named as build tools name theirs (`build`, `out`, `dist`,
  `target`, `node_modules`, `DerivedData`, `_build`, …),
- git ignores it and tracks no file in it, and
- it holds no repository of its own.

The question says how large it is, when it last changed, and which files in
it look like keys. The node looks at the folder again before it deletes it,
and leaves it alone while a program has a file in it open. A no holds for
two weeks. Folders that hidden folders, `Documents`, `Desktop`, `Library`
and the like hold are never looked at.

### Turning it off

- `"disk_clean": false` in a node's `node.json` (then `fridolin node stop`
  and `start`): the core never deletes anything there.
- `disk.dry_run` `true`: it only reports, everywhere.
- `disk.enabled` `false`: it does not look at all.

In a lockdown it only reports too.

## Where it shows

- The dashboard's Overview page, card **Disk space**.
- `fridolin disk status`, and `fridolin doctor`, check `disks`.
- `GET /api/disk` ([API.md](API.md)), and `system_status` for the core
  brain.
- The audit log, kind `disk`: each cleanup and each answer about a folder.
- `core/disk.json` in the data dir: what it saw last, and what it told you.
