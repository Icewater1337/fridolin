Fixes #862

## What was wrong
When Android asked for the install confirmation while the app was off-screen and it was not answered, the build stayed marked `installing` for 10 minutes (`INSTALLING_MS`), so a tap on **Install update** did nothing.

## Fix
- `Updater.confirm` clears `installing`/`installing_at`: the build waits for the owner.
- `UpdatePolicy.install`: a forced install of a build with `confirm == ready` goes ahead at once, before the 10-minute rule.
- `UpdateReceiver`'s abort text and the dashboard's `confirm` text no longer mention the removed notification (match docs/PLAUD.md, "Declined, Install update asks again").
- Test: `install(1, UpdateState(ready = 2, confirm = 2, installing = 2, installingAt = now), now, forced = true)` is true (fails before the fix).

## Assumptions
- The code keeps no saved confirmation intent, so a forced install installs again rather than re-opening one.
- Unforced paths are unchanged (#866 is separate). No golden files needed changes (none contain the old texts).
- Not run locally: `make check` (Go compiler is killed in this sandbox's memory limit, in `internal/app`, untouched here) and the Android build (Gradle). CI has to prove these.

🤖 Generated with [Claude Code](https://claude.com/claude-code)
