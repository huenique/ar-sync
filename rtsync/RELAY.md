# rtsync relay: setup and operations

The relay is the main route between the two laptops when they are apart. It runs on our droplet at `https://mesh.silongstrategies.com/rtsync/`. It stores and forwards **ciphertext only**. The store's key never goes to the droplet.

## How it works

- **Keys.** Each value is derived from the store's shared key (`key` in `rt.json`) with HKDF-SHA256, each under its own label:
  - `enc`: the AES-256-GCM key. It never leaves the laptops.
  - `store-id`: the store's mailbox name on the relay.
  - `auth:A`, `auth:B`: each laptop's bearer token. The relay keeps only `sha256(token)`.
  - `epoch:<seed tag>`: names one seeding, so a reseed starts with empty mailboxes.
- **Sealing.** Each change batch (`rt.Batch`, gzipped) is encrypted with AES-GCM and a random nonce. The store, origin laptop, kind and seq range are bound in as associated data, so the relay can't relabel, reorder or move a segment without decryption failing.
  - Each laptop also seals a small status: its hello, plus how far it has applied the other laptop's changes. This is the same as the OneDrive ack file.
- **What the relay can see.** The store id, laptop names, seq numbers, sizes and timings. Nothing else.
- **Push.** Every 250 ms, each laptop sends its settled changes. Changes are held 2 s first (`settleMs`) so a receipt travels whole.
  - The resend point is recomputed from the relay's own listing and the peer's sealed ack. A wiped relay, expired segments or a failed push are resent, never skipped.
- **Pull.** A long-poll (`/v1/wait`, 25 s) wakes the main loop as soon as the peer pushes. The main loop fetches, opens and applies through the normal engine.
  - Asking for `after=N` tells the relay the laptop has applied up to N, so the relay deletes those segments.
- **Route order.**
  1. Relay.
  2. LAN, if a peer address answers.
  3. OneDrive, only after the relay has been unreachable for `relayFailoverSec` (default 60).

  When the relay answers again, the next pull uses it. OneDrive segments are still written every minute, so the backup route is current when it's needed.
  - Every route applies through `rt.Apply`, which skips any seq already applied. Switching routes can't apply a change twice.
- **Retention.**
  - Deleted once the peer acknowledges them.
  - Unacknowledged segments are deleted after the TTL (14 days).
  - After a TTL expiry, the sender resends from its own log, because rows the peer hasn't acknowledged are never pruned there. But the sender must be online. A laptop away more than 14 days can't catch up from the relay alone while the other laptop is off.
  - Shorter TTL: less ciphertext kept. Longer: more independence.
- **Limits.**
  - 32 MiB per push (nginx allows 33m), because Product and ProductGroup carry an `Image` blob. The client halves its page when refused.
  - A single change over the limit is not re-uploaded. The sender flags it in its sealed status, and the peer then reads OneDrive for it even while the relay is up. Later changes go by the relay again.
  - 512 MiB and 100,000 segments per store.
  - 20 requests/s per laptop (burst 60), and 2 open long-polls.
  - 20 bad auths per address, then one try per 30 s. Only bad attempts count, so one laptop with a wrong key can't lock out the other behind the same NAT. After a 401 or 429 the sidecar waits 30 s before trying again.
- **Logs.** Store id prefix (8 characters), laptop, seq range, bytes and status code. No payloads, no tokens. nginx's access log has the paths only.

## Server (once)

From `rtsync/deploy/relay` in Git Bash:

```
./deploy.sh
```

It does the following:
- cross-compiles a static `arsync-relay`
- copies it with the `Dockerfile` to `silong:/opt/rtsync-relay`
- runs the `rtsync-relay` container:
  - `127.0.0.1:47900`
  - non-root (65532)
  - read-only root filesystem, all capabilities dropped
  - 256 MiB memory
  - log rotation
- data: `/var/lib/rtsync-relay/data`
- config: `/etc/rtsync-relay/stores.json` (`root:65532`, mode 640)

nginx (done 2026-11-29; backup `/root/nginx-backup-rtsync-20261129-051345`):
- `nginx-location.conf` is in the `mesh.silongstrategies.com` 443 block of `/etc/nginx/sites-available/meshcentral`, before `location /`.
- After any nginx change, run `nginx -t`, then `systemctl reload nginx`. Then check:
  - mesh login is 200
  - `/agent.ashx` websocket is 101
  - `/staff/` is 401
  - `/rtsync/v1/health` is 200

## Adding the store (at install)

1. Generate the key on one laptop (`openssl rand -hex 32`). Put it in both laptops' `rt.json`, then add:

   ```json
   "relayUrl": "https://mesh.silongstrategies.com/rtsync",
   "relayFailoverSec": 60
   ```

2. On one laptop, run `arsync-rt relay-creds -config rt.json`. It prints the store id and the two token hashes, and nothing that can decrypt.
3. Merge that entry into `/etc/rtsync-relay/stores.json` on the droplet. The relay reloads it within a minute (`docker logs rtsync-relay` shows `config: N store(s)`).
4. After a reseed (kill switch, then seed again), run `arsync-rt relay-reset -config rt.json` once on one laptop, before starting the sidecars. Seed tags come from the max Ids, so an unchanged database gets the same tag, and old acks on the relay would otherwise look like a restored database.

Removing a store from `stores.json` deletes its data on the relay at the next sweep (within a minute).

## Checking it

- `arsync-rt status -config rt.json` shows `route` (the last route that worked: relay, lan or share), `relayUrl`, and `relayDownSince` (empty while the relay answers).
- The sidecar log shows `route: relay -> share`, `relay unreachable: ... (OneDrive after 60s)` and `relay reachable again after ...`.
- `docker logs rtsync-relay` on the droplet shows pushes, acks and expiries.

## Known limits

- **A half-up relay.** If the relay serves pulls but refuses one laptop's pushes (disk full, quota, that laptop misconfigured), the other laptop's pulls keep succeeding. It never fails over to OneDrive, so the refused laptop's changes wait until the relay recovers. Nothing is lost, and the refused laptop logs the error, but OneDrive doesn't cover this case.
- **No alerting.** Nobody is told when the relay is down. The laptops fall back to OneDrive after 60 s.
- **One droplet.** A droplet outage means OneDrive speed until it's back.

## Tests

- `go test ./relay ./node`:
  - sealing, tamper and relabel rejection, wrong key
  - token, store and epoch auth
  - limits, TTL, restart persistence
  - no plaintext or tokens in the relay's files or logs
  - relay down → OneDrive after 60 s → back to relay, each change once
  - long offline with expired segments
  - duplicate delivery over relay, LAN and OneDrive, and a wiped relay
  - kill-switch drain over the relay alone
  - a restored database stopping itself
  - an oversize change going by OneDrive
  - the real push, long-poll and wake loops (`Run`, also under `-race`)
- End to end through the deployed relay, with synthetic databases and a throwaway key whose creds are in `stores.json`:

  ```
  RTSYNC_RELAY_URL=https://mesh.silongstrategies.com/rtsync RTSYNC_RELAY_KEY=<hex> go test ./node -run TestRelayEndToEnd -v
  ```
