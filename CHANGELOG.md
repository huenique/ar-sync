# Changelog

## v1.2.2

- **Fix: updates failed on every laptop since v1.1.8.**
  - Installing has to replace `rt\arsync-run.exe`, the no-window launcher. That launcher was running at the time, because the update task itself and the real-time supervisor both run through it, so the copy failed and the update rolled back.
  - Because of this, the till stayed on v1.1.9 and the office laptop on v1.1.8, even though the update task ran.
  - An update now moves a running program aside (`*.old-<id>`) and copies the new one in. Windows allows this for a running program. The moved-aside copies are deleted on the next update.
  - The rollback works the same way.

## v1.2.1

- **Updates install whenever a laptop is on.** The real-time supervisor (`rt-run.ps1`), which runs the whole time a laptop is on, now checks for a new release 5 minutes after it starts and then every hour.
  - Before this, updates ran only at 03:00 and at logon. Both shop laptops are off at 03:00, and waking from sleep or a fast-startup boot isn't a logon, so neither laptop installed v1.1.9 or v1.2.0 for days.
  - The check runs `update.ps1` in its own windowless process. Installing swaps the sync sidecar only and never closes Aronium.
  - The 03:00 and logon triggers stay as they are.

## v1.2.0

- **The encrypted relay is now the main route between the two laptops.**
  - Changes go through `https://mesh.silongstrategies.com/rtsync` within seconds, wherever the laptops are.
  - Everything is encrypted on the laptops. The relay only stores and forwards ciphertext, and the store's key never leaves the laptops.
  - OneDrive stays as the backup route. The laptops switch to it after 60 seconds without the relay, and switch back when the relay answers again. No change is applied twice.
  - Turned on by `relayUrl` in `OneDrive\aronium\rt-golive\settings.json`. The sidecar picks it up when this update installs. Aronium isn't restarted.
- **The office laptop's receipts stay in their own number block every year.**
  - Aronium numbers receipts per year, so on Jan 1 the office laptop's counter would start again at 1 and clash with the till.
  - Through December, the office laptop now creates next year's counter at 500000 ahead of time. Its first receipt of 2027 is `27-200-500001`, even if it's made at midnight.
  - The till's numbering is unchanged.

## v1.1.9

- **Fix:** if the till's merge keeps failing, it now keeps one backup of `pos.db` per office package instead of one per attempt. After three failures in a row it retries every 10 minutes. Before this, a lasting error meant a new 16 MB backup every 30 seconds. Found by running the till's real update path end to end from v1.0.4.

## v1.1.8

- **No more flashing windows.**
  - Every scheduled task and the toast buttons now start their script through `rt\arsync-run.exe`, a small launcher built in this repo. It starts PowerShell with no window at all.
  - Before this, `powershell.exe -WindowStyle Hidden` still opened a console or Windows Terminal for a moment, and the 5-minute check made that flash every 5 minutes on the viewing laptop.
  - The real-time sidecar is now a windowless program too, and so are the PowerShell hooks it calls.
- **The viewing laptop's 5-minute restore check is removed** once real-time sync is set up. It had nothing left to do there.

## v1.1.7

- **Fix:** the Loss and damage document that reverses a duplicate delivery now has every date Aronium expects. Before this, its empty `DueDate` would have crashed Aronium's Documents screen on both laptops (found on a real Aronium 1.52.2).
- **Duplicate deliveries:**
  - Without a matching supplier reference number, a delivery is reversed automatically only if both copies were entered within 2 hours of each other.
  - With the same date but 2-24 hours apart, it's a warning only.
  - With a matching reference number, the limit stays at 24 hours.
- **Undo:** delete the correction document in Management > Documents. Checked on a real Aronium: this puts the stock back, and the sync carries it to the other laptop.

## v1.1.6

- **Fix (before the till joins):** dates synced to the other laptop, or merged in at go-live, kept their exact stored text. Before this, the Go SQLite driver rewrote them as `2026-11-29 00:00:00 +0000 UTC`, which Aronium may not read. Date columns are now read as raw text.
- **Stock counts converge.**
  - An inventory count travels as "set to X at time T". Stock changes entered after T are added on top. Changes entered before T are already in the count, so they are ignored.
  - If both laptops count, the later count wins. Counting the same item on both laptops no longer doubles it.
- **A delivery entered on both laptops is reversed automatically**, once, by the laptop that entered it second.
  - It's reversed with a visible "Loss and damage" document that names both delivery numbers. To undo, delete that document (then check those items' stock). Nothing is deleted automatically.
  - Strong match only: same supplier, exactly the same products and quantities, the same supplier reference number (or the same date when either has none), and entered within 24 hours of each other.
  - Weaker matches stay a warning.
- **The office laptop also reloads new prices** with the idle-safe restart.

## v1.1.5

- **Idle-safe close and restart.** Aronium is closed gracefully (never forced) only when all three hold:
  - Nobody has used the laptop for 15 minutes. After shop hours (Mon-Sat 8-18, and all of Sunday), 2 minutes is enough.
  - The selling screen shows an empty receipt.
  - No dialog or form is open.

  Aronium keeps an unpaid receipt only in memory and drops it on close, so this check is strict. If Aronium doesn't close within 30 seconds, it's left alone.
- **The office laptop joins by itself** the first time Aronium is idle like that. It shows "Syncing with the till, Aronium will reopen in a moment." and reopens Aronium right away.
- **Both laptops reload new prices and products** with the same idle-safe restart. The till's restart prompt stays for when it is busy.

## v1.1.4

- The office laptop never asks anyone to do anything.
  - The real-time task starts right at logon, so the office laptop can finish joining before Aronium opens.
  - Otherwise it joins the next time Aronium is closed or the laptop restarts. Until then it works as usual, and nothing it does is lost: it is carried over when it joins.
  - Its only notice is informational.

## v1.1.3

- **The office laptop can be used while it waits for the till.**
  - Edits, sales, deletes and stock changes made after it was packed are carried over when it joins. They are applied as its own logged changes, so they reach the till too. Nothing blocks, and nothing has to be retyped.
  - While it waits, its receipt counter is already in the office block (500000 and up), so its sales never take a number the till uses. A receipt that still clashes is renumbered, with the old number kept in its internal note.
  - It joins only when Aronium is closed on it. It never closes Aronium itself.

## v1.1.2

- The real-time sidecar refuses to start a second copy on the same laptop. It holds 127.0.0.1:47801 while it runs.

## v1.1.1

- **Fix:** the real-time supervisor (`rt-run.ps1`) failed on every restart check after its first, because `rt.json` has no `relayUrl` yet. The sidecar kept running, but would not have been restarted if it stopped.

## v1.1.0

- **Real-time two-way sync** (`rt\arsync-rt.exe`, the "AroniumSync RT" task). Both laptops can sell and edit, and each change reaches the other in seconds to a minute, through OneDrive.
- **Joining happens by itself, without closing the till:**
  - The office laptop's changes since its last restore are packed into `OneDrive\aronium\rt-golive`.
  - When the till next runs the sync, it backs up `pos.db`, adds those changes in one short write, and publishes a copy.
  - The office laptop takes that copy the next time Aronium is closed on it.
  - Office receipts that reused a till number get numbers in the office block (500001 and up). The old number goes in the receipt's internal note.
- **Products and prices from the office laptop** reach the till's selling screen after an Aronium restart. A prompt asks for the restart when no customer is waiting. The till never restarts during the day.
- **One-way sync stays as a fallback.**
  - The selling laptop keeps publishing.
  - The viewing laptop never restores over `pos.db` once real-time sync is set up.
  - To go back: run `arsync-rt kill -both`, then remove `rt.json` on both laptops.

## v1.0.4

- **Fix (could lose sales):** a viewing laptop with no restore stamp is now always paused.
  - Before this, v1.0.3 compared its receipt and payment counts and highest Ids with the selling laptop's copy. If they matched, it lifted the pause and restored, which overwrote the viewing laptop's own sales.
  - Each laptop numbers receipts and payments on its own, so the same Ids and Numbers can be different sales. Seen live on 2026-11-27: both laptops had Documents 33617-33619 with different totals.
  - Laptops that have a stamp, which is every normal install, weren't affected. They're compared only with their own baseline.

## v1.0.3

- **Fix:** the viewing laptop no longer pauses sync when nobody sold anything on it.
  - Before this, opening a shift (starting cash), a Z report, or Aronium updating a product or customer while it was open counted as "sales made here". The pause showed "Sales were recorded on this laptop" for days.
  - Now only new receipts, receipt lines or payments since the last restore pause sync. The restore stamp records those counts and highest Ids as its baseline.
- A pause left by an older version with no sale behind it is lifted automatically on the next check. A pause with a real sale behind it stays.

## v1.0.2

- **Fix:** the auto-updater failed and rolled back on laptops whose Windows user folder has a space, such as "M.O FLORES CONS".
  - Windows gives such a folder a short name like `M8F8E~1.OFL`. The updater mixed the short and long forms when working out where each file goes, so files landed in a stray `age\` folder.
  - Paths are now normalized and relative paths are built from the folder walk.
  - Laptops on v1.0.0 or v1.0.1 still have the broken updater, so install v1.0.2 once with `install.ps1`. Updates work by themselves after that.

## v1.0.1

- **Fix:** Aronium now reopens in its own folder after **Update now** or **Take over**. Before this, it started in the folder of whatever reopened it, often System32. It then couldn't find its `Lang\` files, so every label showed a raw key like "Order.Subtotal".
  - If a laptop already shows those keys, close Aronium and open it again from its usual shortcut.

## v1.0.0

- First release: one-writer sync, takeover and hand-back, and self-update from GitHub releases.
