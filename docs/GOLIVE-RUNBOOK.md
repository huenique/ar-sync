# Go-live runbook: the till joins real-time sync (unattended)

Nobody has to be at the till. This page says what to expect, where to look, and what to do if something goes wrong.

## What happens by itself

1. **The till (A, LAPTOP-MB7LH62P) logs on.** Its old ar-sync, v1.0.2 to v1.0.4, has two tasks:
   - Publish runs 3 minutes after logon and every 15 minutes.
   - Update runs 10 minutes after logon and daily at 03:00. It downloads the latest release, checks its SHA-256 and installs it. Proven on clean v1.0.2 and v1.0.4 installs.
2. **The first publish after the update** registers the "AroniumSync RT" task.
   - Its sidecar reads the key from `OneDrive\aronium\rt-golive\key.txt`.
   - It finds the office laptop's changes in the same folder and backs up `pos.db` once (`%LOCALAPPDATA%\AroniumSync\backups\pos-before-realtime-*.bak`).
   - It merges them while Aronium stays open, then publishes `till.db` for the office laptop.
   - Proven end to end from a clean v1.0.2 install: about 25 minutes from logon to joined.
   - Database locks: the longest write is about 0.3 s, and reads are about 1.5 s in short pieces. Aronium waits; it doesn't fail.
3. **The office laptop (B) takes `till.db`** the next time Aronium is closed on it, or when it has been idle for 15 minutes with an empty receipt. In that case it closes Aronium gracefully, joins, and reopens it.
4. **Both laptops compare an Id-free digest when idle.** The result goes to `rt-golive\verify-result.json`.

The till keeps selling throughout:
- Aronium is never force-closed.
- The 15-minute one-way publish keeps running as a fallback.
- No window appears.

The till restarts Aronium by itself only to load the office's new prices, and only when:
- nobody has touched it for 15 minutes, the receipt is empty and no dialog is open; or
- it's after closing time.

## Where to look

`/root/sync-verify.log` on `silong`. The cron job `/opt/meshcentral/rtreport.sh` writes one block every 30 minutes, for whichever laptop is online:

```
LAPTOP-MB7LH62P ver=v1.1.9 role=seller rtTask=Running sidecars=1 aronium=True rtjson=True
  status-A.json {"node":"A","step":"till is live; copy published for the office","done":true,...}
  status-B.json {"node":"B","step":"office is live","done":true,...}
  verify-result.json {"same":true,"all":"…"}
```

**Success:** status-A and status-B both `done:true`, then `verify-result.json` has `same:true`.

## Likely problems

| What the log shows | Meaning | Do |
|---|---|---|
| A `offline`, or `ver=v1.0.x` for more than an hour after A is online | The update hasn't run yet | Run `dofile.sh "$A" bupdtask.ps1` (it runs the laptop's own Update task, with no window). |
| `waiting for the office laptop's changes` or `waiting for OneDrive to bring …` | A's OneDrive hasn't synced `rt-golive` yet | Wait. If it lasts more than an hour, check that OneDrive is running on A. |
| status-A has `error` under `merging the office's changes` | The merge failed. **The till is unchanged and selling as before.** One backup is kept. It retries every 10 minutes after three failures. | Read the error. A `FAIL` check means the office's changes don't add up: repack B (`golive-pack`, see below), then delete `rt-golive\till.json` if present. |
| status-B `waiting for Aronium to be idle or closed` | Normal. The owner is using Aronium. | Nothing. It joins when Aronium is closed or idle, or at the next restart. |
| `Paused: Aronium versions differ` | Aronium was updated on one laptop only | Update Aronium on the other laptop. Sync resumes by itself. |
| `restored from an older copy` | Someone restored `pos.db` from a backup | Stop. Use the kill switch, then reseed both laptops. |
| `verify-result` `same:false` | The laptops differ in the listed tables | Don't wait it out. Use the kill switch on both, then investigate with `arsync-rt verify`. |

## Roll back

1. **Kill switch.** This drains first, so nothing is lost. On either laptop, write this as a script into `/opt/meshcentral/files/` and run it with `dofile.sh`:

   ```
   & "$app\rt\arsync-rt.exe" kill -config "$app\rt.json" -both
   ```

   Here `$app` is the user's `%LOCALAPPDATA%\AroniumSync`.
   - Both laptops then wait until Aronium is closed and every change has gone both ways.
   - Then they remove the triggers and `_rt_` tables.
   - Then delete `rt.json` on both and stop the "AroniumSync RT" task.
   - On B, re-register the 5-minute check: `Register-SyncTasks -Config (Get-SyncConfig …) -Role reader`.
2. **Backups**, only if the data itself is wrong. Restore with Aronium closed, after the kill switch.
   - **Till:** `%LOCALAPPDATA%\AroniumSync\backups\pos-before-realtime-*.bak`, taken just before the merge.
   - **Office:** the same folder, plus `C:\ar-sync-backup\pos-B-before-realtime-20261129-134832.db` (packed at 13:48, Nov 29).
3. **Repack B** if needed:

   ```
   rt\arsync-rt.exe golive-pack -config <pack.json> -base <OneDrive\aronium\aronium-auto-backup-2026-11-27-08-12-58.db> -stamp <state\restore-stamp.json>
   ```

   Run it as the user with `ustart.ps1`. `pack.json` holds node B, dbPath, and shareDir set to `OneDrive\aronium`.

## Driving the laptops (MeshCentral on `silong`)

- **Node ids** (from `/opt/meshcentral/both.sh`):
  - A = `node//S8kXvuk79Zp@ggt0HuB9MZixnkY@P8c82BwXgZCdBA6PMJZs9Alta9Tmc3r1$hev`. Single-quote it, because it contains `$hev`.
  - B = `node//Q5JS0qfQGd4QfH369fWkqgXk9yHyxjDrYuMhNUcwcoggpfOrMggHZXXuZFVN7Iqo`.
- **Always:** write a script to `/opt/meshcentral/files/<name>.ps1`, then `TMO=300 /opt/meshcentral/dofile.sh "$A" <name>.ps1`. It runs as SYSTEM.
- **For the user's session:** inside the script, call `C:\ar-sync-backup\ustart.ps1 -Exe "$app\rt\arsync-run.exe" -Arg '"<script>"'`. That's a one-shot task with no window.
- **Never** use an inline multi-line `run.sh … --powershell`. It hangs the agent's command queue (seen 2026-11-29). To clear it, kill only the stuck `powershell -command -` child of MeshAgent with `sh.sh`.
- **For long jobs**, wrap them in `nohup … &` on silong. SSH drops long sessions.
- **Status now:** `/opt/meshcentral/rtreport.sh`. Live progress on a laptop: `dofile.sh "$X" rtstat.ps1`.
- **Never** force-kill Aronium. Never print customer names, emails or phones.

## Relay (since v1.2.0)

- Route order: relay (`https://mesh.silongstrategies.com/rtsync`), then OneDrive after 60 s without the relay.
- Turned on by `OneDrive\aronium\rt-golive\settings.json` (`relayUrl`), written Dec 1, 2026. The store is registered in `/etc/rtsync-relay/stores.json` on `silong` (store id and token hashes only, no key).
- Check: `docker logs --tail 20 rtsync-relay` on `silong` shows each laptop's pushes and acks. `rt.log` on a laptop shows `route: relay -> share` when it falls back.
- More: `rtsync/RELAY.md`.
