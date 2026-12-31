# The git server

Fridolin has a git server of its own. It holds repositories that exist
nowhere else, and repositories linked to a project on GitHub or GitLab,
whose pushes go on to the original. One machine of the fleet holds them,
which the owner picks on the dashboard's **Git** page, and the core backs
them up.

It is Fridolin's own code around plain git: no Gitea, no second set of
users, no database. It speaks git's smart HTTP protocol, so every git
client works with it.

## Turning it on

Dashboard → **Git** → **Turn on**. Then:

- **Add a repository** makes one that lives only here, or links a project
  on GitHub (through the connected GitHub app, [GITHUB.md](GITHUB.md)) or
  GitLab ([CONNECTIONS.md](CONNECTIONS.md#gitlab)).
- **New access token** gives a machine of yours access. The token is shown
  once; the server keeps only its hash.

```bash
git clone https://fridolin-core.<tailnet>.ts.net/git/notes.git
```

Git asks for a user name (any will do) and a password: the token. The
address is the core's on the tailnet, whichever machine holds the
repositories, so it stays the same when they move. On the core's own
machine `http://127.0.0.1:8765/git/notes.git` works too.

For a checkout of a linked repository, keep the original as the address to
fetch from and send only pushes through Fridolin:

```bash
git remote set-url --push origin https://fridolin-core.<tailnet>.ts.net/git/fridolin.git
```

`gh`, FrIDE and everything else that reads the remote still find the
project on GitHub.

## Linked repositories

A linked repository has two copies that people change: the one here, and
the original, where pull requests merge and colleagues push. A mirror as
other git servers make it (`git push --mirror`) overwrites the original
with its own state, and with it whatever others pushed there. Fridolin
never does.

- **The original goes first.** A push arrives here, is checked, and is
  pushed to the original before it counts here. Each branch is pushed with
  a lease: only if the original still has the commit Fridolin last saw
  there. When the original refuses, the push is refused, with the
  original's own words.
- **What changes on the original comes back.** Before it answers a clone,
  a fetch or a push, and every five minutes, Fridolin fetches the
  original. GitHub and GitLab never connect to Fridolin.
- **Only branches and tags** go either way, never `refs/pull/*` or
  `refs/merge-requests/*`.
- **The original does not answer** (it is down, or the network is): pushes
  to other branches than the default one are kept here and sent later;
  the page says so. Pushes to the default branch, tags and
  deletions are refused, because someone else may be changing them.
- **Fridolin has no sign-in** for the original (the connection is gone, or
  the app may only read): the same, and the push says what is missing.
  When it stays so, Fridolin tells the owner.
- **Both sides changed** while a branch waited: Fridolin stops for that
  branch, tells the owner, and the page offers two ways out. **Keep
  them only here** takes the original's branch and keeps the commits from
  here as the branch `kept/…`, which stays on this server. **Send them as
  a new branch** pushes them to the original beside its own. Neither overwrites a commit on either
  side. A tag that is another one on each side is stopped the same way,
  whichever commit is the later one.

**Branches that stay here.** Every branch pushed here goes to the
original, and on a public repository everyone can read it. Patterns such
as `wip/*` name branches that stay on this server; `kept/*` always does.

### Checks before a push goes on

New commits are checked before they leave for the original:

- **Commit emails** that must not appear, such as `*@example.com`.
- **Words** that must not appear in a commit message or an added line.
- **Secrets**: what looks like an API key or a token in an added line.

A push that fails one is refused with the commit and the file, and nothing
of it stays here. A repository may turn the secret check off (test data
often looks like a secret). The emails and words hold for every linked
repository, except that a repository may allow an email the server's list
refuses: the work address belongs in the work project.

In a **lockdown** (`!lockdown`, [BRAINS.md](BRAINS.md)) the server only
reads: it refuses pushes, exchanges nothing with an original and moves no
repositories until it is unlocked.

The checks hold for pushes that come through this server. Someone who has
their own access to the original can still push there directly.

### What the original must allow

- **GitHub**: the app needs *Contents: Read and write*, and *Workflows:
  Read and write* for pushes that change `.github/workflows`. Fridolin
  makes a token for that one repository, for an hour at most.
- **GitLab**: the token of the GitLab connection, with `write_repository`.

## Which machine holds the repositories

At first the core does, in its data folder. The Git page moves them to a
node, back, or to another node:

1. The node offers `git-host` ([NODES.md](NODES.md)), which an approved
   node does on its own when it has git 2.31 or newer. Picking it on the
   Git page is the owner's approval.
2. **Move the repositories** copies every repository, compares every branch
   and tag, and only then switches. Meanwhile fetching works and pushing
   is refused. The old copies go to the old machine's trash for 30 days.

Git clients still talk to the core, which passes the traffic through the
connection the node already holds: the node opens no port, and knows no
password. For a push to a linked repository the core gives it that
repository's token with the request; the node keeps it in memory only.

While the node is offline the git server is too, and says so. When it does
not come back, **Use the backup copies** on the page brings the
repositories up on another machine from the core's copies. One without a
copy is named and stays missing; the others come up. A machine that comes
back later still has its old repositories in `git/repos`.

## Backups

Every ten minutes the core fetches a copy of each repository that changed,
wherever it is held: one file per repository (a git bundle, which `git
clone` opens by itself), checked before it replaces the last one. The
copies, not the repositories, go into the backups: git repacks its files
often, which would fill the snapshots and trip the guard against mass
deletion.

Each repository says where its copy may go:

| Backup | The copy goes to | Default for |
| --- | --- | --- |
| Everywhere | The cloud snapshots, core exports and node targets | local and GitHub repositories |
| Only my machines | Node targets that take the data folder, never the cloud | GitLab repositories |
| Off | Nowhere; the core keeps none | |

A repository set to *Only my machines* says so on the page when no node
target takes the data folder: then its copy is on the core alone. Such
copies are not in a core export either, so they do not travel with a core
move, and the move's report names them. Hold the repositories on a node,
which a core move does not touch, or link them: a linked repository is
fetched again.

After a restore, or on a new core, repositories that are missing come back
from their copies by themselves.

## FrIDE

A FrIDE instance ([NODES.md](NODES.md#fride-instances)) uses the git
server without any setting of its own, for the repositories
`fride.instances` names:

- One that lives only here is named with its address here, and cloned with
  a token that opens this instance's repositories and no others.
- One whose original is linked here keeps fetching from the original, so
  `gh` and FrIDE find its pull requests, and pushes through this server.

When a repository has no pull requests, because it lives only here or is
on GitLab, Fridolin sees by the commits that a task's work was merged.

## Limits

- No pull requests or issues for repositories that live only here: FrIDE's
  own review does that work.
- No Git LFS: a push that uses it is refused by the client.
- While the core is down, so is the git server. Checkouts of linked
  repositories still fetch from the original.

## Files

| Path in the data folder | What it is |
| --- | --- |
| `git/server.json` | The settings, the repositories, and the tokens' hashes. It goes into the snapshots and exports, so the names and addresses of linked GitLab projects do too, encrypted like the rest |
| `git/repos/<name>.git` | The repositories, while the core holds them |
| `git/trash/` | Removed and moved ones, for 30 days |
| `git/copies/<name>.bundle` | The copies that may go to the cloud |
| `core/git-copies/<name>.bundle` | The copies that stay on the machines |

On a node they are in `git/` in the node's state dir.

## How it is built

- `internal/gitrepo` keeps bare repositories in a folder and does
  everything that touches them: serving git's protocol by running
  `git upload-pack` and `git receive-pack`, the checks, the exchange with
  the original, bundles, the trash. The core and the nodes run the same
  code. It never decides who may do what.
- Its `pre-receive` hook is where a push waits: git has the new objects in
  quarantine, and nothing is kept unless the checks pass and the original
  took the push.
- `internal/gitserver` is the core's side: the state file, the tokens, the
  HTTP handler, which machine holds the repositories, the copies and the
  move.
- To a node, one operation is a session on the node channel: `git.open`
  names it, `git.write` and `git.read` carry its two streams in pieces.
- Three kinds of hidden refs keep track of a linked repository, none of
  which a client sees: `refs/seen/` is what the original had when it was
  last asked, which a push's lease names; `refs/agreed/` is what both
  sides had in common last, which tells a new commit here from a new one
  there; `refs/gone/` keeps what a branch pointed at before it went, for
  30 days, and, as `<oid>.own-<branch>`, a commit of a branch's own that
  main moved onto, which tells a fast-forwarded branch from a copy of
  main once the branch is gone.
