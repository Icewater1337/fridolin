# Disk space

Fridolin watches the disks it runs on, so that it notices a disk that
runs full before programs start to fail.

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
| low | 40 GB | 10% | it shows on the dashboard |
| tight | 20 GB | 5% | you get a message |
| critical | 8 GB | 2% | you get a message again: programs may start to fail |

A level gets worse at once. It gets better only with a quarter more free
than its limit, so that a disk around a limit does not go back and forth.
You hear of a disk once per level, again after a day while nothing
changed, and once when it has room again (in the app's Updates only).

The limits and the interval are the config's
[`disk`](CONFIGURATION.md#disk).

## Where it shows

- The dashboard's Overview page, card **Disk space**.
- `fridolin doctor`, check `disks`.
- `GET /api/disk` ([API.md](API.md)), and `system_status` for the core
  brain.
- `core/disk.json` in the data dir: what it saw last, and what it told you.
