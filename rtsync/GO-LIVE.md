# Go-live runbook: real-time two-way sync

> **As built (v1.1.x), go-live is unattended.** The manual steps below are the fallback.
>
> 1. **Office laptop (B):** `arsync-rt golive-pack` freezes B's own changes into `OneDriveroniumt-golive` (office.db, base.db, stamp.json, office.json). B's ar-sync then makes the shared key (`key.txt`) and starts the "AroniumSync RT" task, which waits.
> 2. **Till (A):** the release reaches A at logon plus 10 minutes, or at 03:00. Its publish run registers the RT task. The sidecar then:
>    - backs up `pos.db`
>    - adds B's Aronium-module schema
>    - merges B's changes in one short write, with B's receipts that reuse a till number renumbered from 500001
>    - leaves a pending till restart if products or prices changed
>    - publishes `till.db` for B
>
>    Aronium is never closed. If a check fails, nothing is written and `status-A.json` says why.
> 3. **B** takes `till.db` the next time Aronium is closed on it. It keeps its own printer and license tables, sets its receipt counter to the 500000 block, and deletes the shop data and key from OneDrive.
> 4. **Both laptops** write an Id-free digest when idle. `verify-result.json` says whether they match.
>
> Progress is in `rt-golive\status-A.json` and `status-B.json`. The one-way publish keeps running on A as a fallback. B never restores once `rt.json` exists.


**When:** after hours only (the shop is open 08:00–18:00 Mon–Sat, Asia/Manila). Allow 2 hours. If it isn't finished by 07:00, roll back (section 8).

| | A: till | B: office |
|---|---|---|
| Laptop | LAPTOP-MB7LH62P | LAPTOP-MVEPIKMR |
| Windows user | `M.O FLORES CONS` | `Marissa Flores` |
| OneDrive folder | `C:\Users\M.O FLORES CONS\OneDrive` | `C:\Users\Marissa Flores\Desktop\OneDrive` |
| ar-sync role now | seller (`AroniumSync Publish`) | reader (`AroniumSync Check`) |
| rtsync node / role | `A` / `till` | `B` / `office` |

**Rules for every step:**
- Drive the laptops only through `/opt/meshcentral/mc.sh` on `silong`, with the one-shot interactive task as the user. Never use `--runasuser`.
- Before commanding a laptop, check with `meshcentral-setup` that nobody else is commanding it.
- Close Aronium gracefully. Never force-kill it.
- Databases move laptop to laptop through OneDrive only. They never go to the droplet.
- Stop and report on any mismatch. Don't push on.

## 0. Before the evening

- Both branches have landed on `realtime-sync`: the relay (`realtime-relay`) and the duplicate-stock warning. `realtime-reconcile` is merged on top. All Go and Pester tests pass.
- A build of `arsync-rt.exe` and its SHA256 is recorded.
- A is powered on, on AC power, and online in MeshCentral. So is B.
- The user has answered the reconcile list from the dry run (step 2).

## 1. Stop both one-way syncs, back up

1. On A: let a last publish finish. Then disable `AroniumSync Publish`.
2. On B: disable `AroniumSync Check`. A restore over a real-time `pos.db` is the worst possible failure, so nothing below runs until both are disabled.
3. On both: close Aronium gracefully. Confirm that `Aronium.Pos` is gone and that no `pos.db-journal` exists.
4. On both: back up `pos.db` to `C:\ar-sync-backup\pos-golive-<time>.db`. Record the SHA256 and check `PRAGMA integrity_check` = ok.

## 2. Reconcile B's own changes (dry run first)

**Inputs, on B (all copies, under `C:\ar-sync-backup\golive\`):**

- **office:** B's `pos.db` backup from step 1.
- **stamp:** `%LOCALAPPDATA%\AroniumSync\state\restore-stamp.json`.
- **base:** the restored file itself, if the user has it from OneDrive version history (`latest.db` around 2026-11-27 08:30). Otherwise use the `AroniumSync\backups\pos-20261127-08*.bak` taken at that restore: that is B just before the restore, the previous publish. An older base is safe. It can only add items to the list, never wrong writes.
- **till:** A's step-1 backup, brought to B through OneDrive (`OneDrive\aronium\golive\A.db`). Check its SHA256 against the one recorded on A.

**Dry run:**
```
arsync-rt reconcile -base base.db -office B.db -till A.db -stamp restore-stamp.json -dry
```

The report holds Ids and counts only.

**Expected from the 2026-11-28 survey:**
- inserts: Document 3, Payment 3, DocumentItem 9, Product 1 (3643), plus the Stock of 3643
- `goneOnTill` contains Payment 38198
- the list holds the receipt-number clash (B's 33617–33619 reuse the till's numbers)

**Stop when:**
- the report differs from that by more than items the user has already accepted
- any check starts with `FAIL`
- `stockByHand` is not empty and the user hasn't decided it

## 3. Build the merged file

```
arsync-rt reconcile ... -out merged.db -accept
```

Use `-accept` only after the user has read the list. Then check:

- **The result:** `written: true`, `engineNotes` empty, `integrity_check` = ok, no `_rt_` objects.
- **Row counts:** merged = till + inserts for Document, DocumentItem, Payment and Product.

Then build B's copy of the merged file:

1. Copy B's per-PC tables (`ApplicationProperty`, printer tables, `PrintStation*`, `SecurityKey`) from B's backup into a copy of the merged file. ar-sync's restore does the same thing (`Copy-PerPcTables`).
2. On that copy, set the receipt counter to the office block: `UPDATE Counter SET Value=500000 WHERE Name LIKE 'Document.200.%'`. Leave every other counter as it is.

## 4. Swap in and seed

1. **Files:**
   - A gets `merged.db` (via OneDrive) as `pos.db`.
   - B gets its own copy from step 3.
   - Check each SHA256 after copying.
2. **Seed:**
   - On A: `arsync-rt seed -db pos.db -node A`
   - On B: `arsync-rt seed -db pos.db -node B`
   - Both must print the same seed tag. If they don't, stop: the files were not the same.
3. **Check before going on:** run `arsync-rt verify` on both and compare with `-against`. It must say `same`.

## 5. Install

- `rt.json` on each laptop: node, peer, role, dbPath, relay settings, shareDir, notifyCmd, laterFile. The relay field names come from the relay branch.
- **Shared key:**
  - Generate it on A. Hand it to B through a one-off file in OneDrive, and delete the file once B has read it.
  - Never put it in MeshCentral command text, on the droplet, or anywhere it stays in OneDrive.
- **Logon task:** `arsync-rt run -config rt.json`, as the user, restarting on failure.
- **ar-sync:**
  - Leave the one-way tasks disabled; they are the rollback.
  - Keep ar-sync's toast protocol registered, because `rt-notify.ps1` uses it.

## 6. Verify live

1. Start Aronium on both laptops normally, with WorkingDirectory `C:\Program Files\Aronium`. `arsync-rt status` should show triggers on, the peer seen, and no pause.
2. **Test edit A→B:** on A, change a test product's price, for example a product made for this purpose. Within a minute B's `verify` Product hash must match A's, and B shows the restart toast if B is the till role (it isn't). Then change it back.
3. **Test edit B→A:** on B, the same in reverse. A, the till, must show the toast "Prices/products updated from the office…". Press Later.
4. **Test sale:** ring a ₱0 test sale on B, or none if the user prefers. The receipt number must be in the 500001 block. Check that it appears on A and that A's stock moves once. Then void or delete it the normal way.
5. Run `arsync-rt verify -against` both ways. It must say `same`.
6. Report: commit, the exe's SHA256, the seed tag, the verify `all` hash, the test results, and anything skipped.

## 7. Morning

At 07:30, check `status` on both laptops: no pause, and nothing set aside.

## 8. Roll back (rehearse once before the shop opens)

1. Run `arsync-rt kill -both`. It waits until Aronium is closed on both laptops and every change has gone both ways. Then it removes the triggers and `_rt_` tables, and the office laptop resets ar-sync's baseline.
2. Re-enable `AroniumSync Publish` on A and `AroniumSync Check` on B.
3. If the kill can't drain, for example because a laptop is gone: put the step-1 backups back on both laptops, then re-enable the one-way tasks. Sales made since go-live on B are then only in B's file, so list them.

## Open items

- **New year:** Aronium's receipt counter is per year (`Document.200.2026`). On 2027-01-01 both laptops start a new counter at 0, and receipt numbers would clash again. B needs `Document.200.2027` set to 500000 before its first 2027 sale. Either the sidecar does this, or it goes on a calendar reminder.
- **B's Z report 924 (2026-11-28):** it stays on B only. B's 3 sales from Nov 27 land on A outside any Z, so they will be in A's next End of day. Whether that's right depends on where that cash went. This is the user's call.
