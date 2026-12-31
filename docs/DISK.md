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
and leaves it alone while a program has a file in it open, or when it
cannot tell (lsof failed or was cut short). A yes that comes during a
lockdown, with `disk.dry_run` on or while the node may not clean up
deletes nothing; Fridolin asks again if the disk is still tight after.
A no holds for two weeks. Folders that hidden folders, `Documents`, `Desktop`, `Library`
and the like hold are never looked at.

## Moving files to the cloud

When a disk still lacks room after its cleanup, Fridolin can move files
that nobody uses to the cloud, where the vault keeps its cold files
([VAULT.md](VAULT.md)). **Off by default**: set `disk.move_files` to
`true`. It needs the vault and Google Drive, since a file leaves the disk
only once it has two encrypted copies, in Backblaze B2 and on Google
Drive, and both are shown to be there.

It looks once a day at most for each disk, moves the longest unused files
first, stops as soon as the disk has room again, and moves 5 GB at most in
one round, the vault's own files and the brain folders' together. A round
that moved nothing, or that could not start because the vault was busy,
is tried again at the next check.

**The vault's own files** (recordings, documents and the like in the data
dir) that nobody used for two weeks go when the data dir's disk is the one
that is full, ahead of the vault's usual rules.

**Files in the brain folders** go only when all of this holds:

- it is a document (PDF, Word, Excel, PowerPoint and the like), a picture,
  a recording, a video or an archive, of 256 KB or more;
- it did not change for 60 days, and nobody used it in that time: no brain
  named it in a tool call, nor did your own Claude Code and Codex sessions
  on that machine (Fridolin reads the session transcripts for that, because
  the file system does not say who read a file), and nobody opened it on
  the Files page or the site. A core in its container cannot see your
  sessions, so it asks the node on that machine ("What the node tells
  about your sessions" below). Where nobody can read them, as on a machine
  with neither `~/.claude/projects` nor `~/.codex/sessions`, nothing in the
  brain folders moves, and the dry run and the vault's status say why;
- no script of the brain names it, nor its skills, scheduled agents or the
  instructions at the top of its folder. Fridolin looks for the file's
  name: a script that puts a name together (`invoice-{month}.docx`) or
  takes all files of a folder does not show that it needs them. Keep such
  a folder on the disk with a `.py` file beside the files, or leave it out
  of the backups;
- git does not track it, and it is in no repository of its own;
- it does not lie beside code or below such a folder, nor in a hidden
  folder, `skills/` or `memories/`. At the top of a brain folder, code
  keeps only the files right beside it, not those in the folders below;
- it is not inside a folder that macOS shows as one item, such as
  `talk.key` or `Photos Library.photoslibrary`: Fridolin leaves every
  folder alone whose name has an extension;
- the brain's backup settings and node policies let it into the cloud: what
  stays out of the backups never moves;
- the brain is not at work. Fridolin moves one file after the other and
  asks again before each, also whether the file is still unchanged.

When the disk belongs to a node and its caches could not be deleted, for
example because `disk-clean` still waits for your approval, the brain
folders' files stay: the caches come first.

Notes, databases, code and settings never move.

**What the node tells about your sessions.** The core sends the node the
names of the files that would otherwise go, and the node answers which of
them your Claude Code and Codex sessions named in a tool call in the last 60
days. Nothing else of the sessions leaves the node: no text, no folder, no
name the core did not ask about, and its log only counts. The node answers
only about brain folders (with a `brain.json`) below your home folder on its
machine, so that another machine with a disk of the same size is not
mistaken for the core's. It says no to every other folder, whether it is
there or not. This is a part of `disk-clean` that **needs your approval**
too, also when you approved `disk-clean` before the node offered it: the
Nodes page lists it as `disk-clean (reads your sessions)`.

Claude Code deletes transcripts after 30 days unless its setting
`cleanupPeriodDays` says otherwise. Set it to 60 or more, or a file you last
used 40 days ago in a session counts as unused.

**What you see.** A brain folder with moved files has a list at its top,
`Files in the cloud.md`, with each file's name, size and date; a hidden
`.cold.json` beside where the files were tells the brains the same. You
get a message the first time, and when a round moved 100 MB or more. The
backups know the files are not deleted.

**Getting a file back.** Ask Fridolin for it, or run
`fridolin vault get "/full/path/of/the/file.pdf"`. It comes back to its
place with its old date, and stays for at least another 60 days. It comes
back as a file only its owner may read (mode 0600), without Finder tags
and other extended attributes. The Files page and the site's `/files` show
a moved file with the mark *In the cloud*; opening it there brings it back
too. Fridolin fetches a few moved files each day
as a test, like the vault's other cold files.

Before you take a brain out of Fridolin, get its moved files back: they
are found by the brain's id, so they are out of reach until a brain with
that id is there again.

**Deleting a moved file for good.** Getting it back and deleting it leaves
its two copies in the cloud. `fridolin vault forget
"/full/path/of/the/file.pdf"` deletes both, whether or not the file is
back; a file on the disk stays. The path of a folder does the same for all
moved files below it. **A file that is in the cloud alone is gone then**,
but for the snapshots, which keep what they took of it for as long as
their retention says.

**Check what could go** lists all that would qualify now, by brain, without
moving anything.

### Turning it off

- `disk.move_files` `false`: nothing moves any more; what moved stays
  reachable.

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
- Files that moved: the Vault page, `fridolin vault status`, and
  `GET /api/vault/status`, field `moved`.
- `core/disk.json` in the data dir: what it saw last, and what it told you.
