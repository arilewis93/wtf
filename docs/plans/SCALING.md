# Scaling WTF: Postgres, and what to redesign

> Assessment and plan only; no code changes yet. Written 22 Dec 2026 against `main` at `1cbe714`.
> Every claim about the code cites `file:line` (paths relative to `src/` unless they start with `docs/`,
> `docker/` or `render.yaml`). Nothing here was load-tested; where a number needs a live measurement,
> the section says how to take it and gives an estimate with its basis.

**Goal:** let WTF hold many more users and linked numbers, survive deploys without dropping work,
and run on more than one instance.

**Architecture in one line:** move every store to one Render Postgres; split the process into a
stateless API tier and a worker tier that owns WhatsApp sockets through per-number leases; put
outbound sends, inbound events and webhook deliveries in durable Postgres tables; put media in
object storage.

---

## One-page summary

### Recommendation

**Yes, move to Postgres, but as step 2, not step 1, and for the right reason.** At today's size
(6 of 10 numbers, 14 MB heap, 75 MB on disk) SQLite is not the bottleneck. The binding constraint
is the **Render persistent disk**: a service with a disk cannot run more than one instance and gets
no zero-downtime deploys (Render docs, "Disks"). Postgres is what removes the disk, and only once
the disk is gone can WTF scale out. whatsmeow already supports Postgres natively and the binary
already links the driver (`infrastructure/whatsapp/database.go:37-38`, `cmd/root.go:30`), so the
device/session store moves with a data copy and **no re-pairing**. Our own three app databases need
a small dialect layer (about 280 queries with `?` placeholders, a handful of SQLite-only constructs).

Postgres alone does not make WTF horizontally scalable: **a WhatsApp session can be connected from
exactly one process at a time**. Two instances dialling the same number fight over the session
(`events.StreamReplaced`). So scaling out needs per-number ownership (leases), not a load balancer
over identical replicas.

### Top five changes, in order

| # | Change | Why first | Effort |
|---|---|---|---|
| 1 | **Graceful shutdown, staggered reconnect, raise the instance size, set `WTF_MAX_PHONES` from a measurement** | Cheap; fixes lost in-flight webhooks on every deploy and gives head-room now | S |
| 2 | **Postgres for all four stores** (whatsmeow, chat storage, accounts, OAuth) with a copy-and-cut-over migration; keep media on disk for now | Removes the single-writer limit and the main reason for the disk | M |
| 3 | **Media to object storage** (S3-compatible: Cloudflare R2 or AWS S3) and uploads/QR codes off local disk | Removes the last thing on the disk, so the disk can be detached | S–M |
| 4 | **Durable queues in Postgres:** inbound event log + webhook delivery table with retries, back-off and dead-letter; outbound send queue | Today a webhook is a fire-and-forget goroutine with ~15 s of retries, lost on restart | M |
| 5 | **Per-number leases and a worker tier** (sharding numbers across instances), plus per-key/per-number rate limits and quotas | The step that actually allows more than one instance and zero-downtime deploys | L |

Observability (structured metrics per number) runs alongside from step 1; it is how the limits in
this document get measured instead of estimated.

### Rough cost (Render list prices, Dec 2026) and effort

| Stage | Monthly | What it buys | Effort |
|---|---|---|---|
| Today | ~$7.25 | 512 MB / 0.5 CPU web service + 1 GB disk | — |
| After 1 | ~$25 | 2 GB / 1 CPU (same disk) | 2–3 days |
| After 2–3 | ~$45–55 | 2 GB service, Postgres 1 GB ($19) + storage, object storage ~$1–5 | 1.5–2 weeks |
| After 4–5 | ~$110–140 | 2 × 2 GB workers + 1 small API instance, Postgres 2–4 GB ($40–55) | 3–4 weeks more |

Prices: web service $7 (0.5 CPU/512 MB), $25 (1 CPU/2 GB), $85 (2 CPU/4 GB); disk $0.25/GB;
Postgres $6 (256 MB), $19 (1 GB), $40 (2 GB), $55 (4 GB), storage $0.30/GB (render.com/pricing).

### Decisions for Ari (yes/no) are at the end of this document.

---

## 1. Postgres

### 1.1 What is stored where today

WTF runs four separate SQLite databases on the one disk mounted at `/app/storages` (`render.yaml`,
`disk:` block, 1 GB):

| Store | File | Opened at | Pool |
|---|---|---|---|
| whatsmeow device/session keys | `storages/whatsapp.db` | `config/settings.go:52`, `cmd/root.go:734`, `infrastructure/whatsapp/database.go:30-41` | whatsmeow's own |
| Chat storage (chats, messages, devices + webhook config, Chatwoot links and retry queue, polls, scheduled sends) | `storages/chatstorage.db` | `config/settings.go:89`, `cmd/root.go:665-688` | 5 conns, WAL (`config/settings.go:91-92`) |
| Accounts (users, sessions, passkeys, device owners, API keys, waitlist, settings, audit, companies, ownership challenges: 11 tables) | `storages/accounts.db` | `multiuser/config.go:106`, `multiuser/store/store.go:27-43` | 4 conns (`store.go:32`) |
| MCP OAuth clients and tokens | `storages/oauth.db` | `config/oauth.go:10`, `ui/mcp/oauth/store.go:78-84` | **1 conn** (`store.go:84`) |

Media lands in `statics/media/<device id>` (`config/settings.go:41`,
`infrastructure/whatsapp/event_message.go:361,379`, `multiuser/media/media.go:18`), uploads in
`storages/uploads` with tickets held only in memory (`cmd/root.go:702-705`).

### 1.2 Should we move? Yes, for these reasons

1. **It is the precondition for leaving the disk.** "You can't scale a service to multiple instances
   if it has a disk attached" and "Adding a disk to a service prevents zero-downtime deploys"; on
   deploy "Render stops the existing instance before bringing up the new instance" (render.com/docs/disks).
   Every deploy today is a hard stop of every linked number.
2. **SQLite allows one writer at a time per file.** WAL lets readers run alongside, but every
   message insert, receipt, history-sync batch, Chatwoot link and scheduled-send claim serialises
   on one lock per file, with a 30 s busy timeout (`pkg/sqlite/*.go`, `_busy_timeout=30000`). The
   code already works around contention (comment at `usecase/send.go:209-215`; OAuth pinned to one
   connection at `ui/mcp/oauth/store.go:83-84`). That ceiling arrives with traffic, not with users.
3. **Backups.** Render's disk snapshot is daily, kept 7 days, all-or-nothing, and Render advises
   against using it to recover a database (render.com/docs/disks). Managed Postgres gives
   point-in-time recovery (3 days on Hobby, 7 on Pro workspaces).
4. **whatsmeow supports it as a first-class backend** (16 tables, dialect-aware upgrades in
   `go.mau.fi/whatsmeow/store/sqlstore/upgrades/`), and this repo already has Postgres experience
   and the `lib/pq` driver (`infrastructure/chatwoot/pgimport/conn.go:27`).

Reasons not to rush it: at today's 6 numbers it buys little performance, adds ~$19/month and a
network hop to every key lookup. That is why it is step 2, after the cheap fixes.

### 1.3 Migration: whatsmeow store (the linked numbers' keys)

- **Schema:** let whatsmeow create it. Point `DB_URI` at an empty Postgres database and start once
  with no devices, or run `sqlstore.New(ctx, "postgres", uri, log)` and `Upgrade` from a one-off
  command; it builds the current schema version (`00-latest-schema.sql`, v16).
- **Data copy:** a one-off Go command (`src/cmd/migrate_store.go`) that, with the app **stopped**,
  reads each of the 16 `whatsmeow_*` tables from SQLite and inserts into Postgres in FK order
  (`whatsmeow_device` first). BLOB → `bytea`; SQLite 0/1 → `boolean`; integers unchanged. Verify
  with per-table row counts and a checksum of the key columns.
- **No re-pairing:** the session lives entirely in those rows: noise key, identity key, signed
  pre-key and ADV account in `whatsmeow_device`, plus `whatsmeow_sessions`, `pre_keys`,
  `sender_keys`, `identity_keys` and app-state keys. Copied byte-for-byte, the numbers reconnect as
  themselves.
- **The one hard rule:** the copy must be taken **after** the old process has stopped and before the
  new one starts. Signal ratchets advance with every message; a copy taken while the old process
  still runs produces sessions the phone has moved past (decryption failures, "waiting for this
  message").
- **Optional keys DB:** `DB_KEYS_URI` (`cmd/root.go:429`, `config/settings.go:53`) can stay unset;
  one Postgres database holds both.

### 1.4 Migration: our app tables

What has to change (counted, not estimated):

| Item | Where | Postgres form |
|---|---|---|
| `?` placeholders | ~161 lines in `infrastructure/chatstorage/sqlite_repository.go`, ~114 in `multiuser/store/*.go`, plus `ui/mcp/oauth/store.go` | `$1…` via a rebind helper, or `go.mau.fi/util/dbutil` (already in `go.mod:72` through whatsmeow) |
| `INTEGER PRIMARY KEY AUTOINCREMENT` | `sqlite_repository.go:3055,3092`, `multiuser/store/store.go:93` | `BIGINT GENERATED ALWAYS AS IDENTITY` |
| `LastInsertId()` (unsupported by `lib/pq`) | `sqlite_repository.go:1356` | `INSERT … RETURNING id` |
| `INSERT OR IGNORE` | `ui/mcp/oauth/store.go:227` | `ON CONFLICT DO NOTHING` |
| `sqlite_master` / `pragma_table_info` | `multiuser/store/utc.go:101` (a guard that timestamps are UTC text) | `information_schema.columns`, or drop the guard once columns are `timestamptz` |
| Timestamps compared as text | stated in `multiuser/store/store.go:45-49` | `timestamptz` columns; comparisons become real time comparisons |
| `ON CONFLICT … DO UPDATE` | `sqlite_repository.go:1176`, `store/settings.go:26`, `store/waitlist.go:59` | Same syntax: works unchanged |
| Migrations: append-only string list for accounts (`store.go:54-184`), `CREATE TABLE IF NOT EXISTS` + 12 `ALTER TABLE`s for chat storage (`sqlite_repository.go:2855-3134`) | | One migration list per store with a Postgres variant; start Postgres at the final schema rather than replaying SQLite's history |

**A correctness trap to fix in the same change:** `ReserveOwner` (`multiuser/store/owners.go:105-111`)
enforces "per-user limit and server-wide `WTF_MAX_PHONES`" with a conditional `INSERT … WHERE
(SELECT COUNT(*) …) < ?`. That is atomic on SQLite only because SQLite has one writer. Under
Postgres `READ COMMITTED`, two concurrent link requests can both see `count < max` and both insert.
Use `pg_advisory_xact_lock` on a fixed key (or `SERIALIZABLE` with retry) around it. The same
review applies to the scheduled-send claim (`sqlite_repository.go:1755-1757`), which should become
`… FOR UPDATE SKIP LOCKED`.

Proposed shape: a `pkg/db` package exposing `Dialect` and `Rebind(query string) string`, the three
stores taking `*sql.DB` plus dialect, and the existing repository tests run against both SQLite and
a Postgres test database (Postgres via `DATABASE_URL`, skipped only when unset in local runs, never
in CI).

Data copy for app tables: same one-off command as 1.3, table by table, preserving IDs; identity
sequences set to `max(id)+1` afterwards. Messages and media are retained only 24 hours
(`WTF_RETENTION_HOURS=24` in `render.yaml`), so the chat-storage copy may optionally skip
`messages`/`message_*` entirely and accept losing at most a day of history.

### 1.5 Downtime and rollback

- **Downtime:** data is small (75 MB on the whole disk, media included; read via
  `wtf_admin_settings`). Stop → copy → verify → start on Postgres: **estimate 5–10 minutes**,
  dominated by the deploy itself. WhatsApp holds messages for an offline companion and delivers
  them on reconnect, so inbound messages are delayed, not lost; API sends during the window fail
  and callers must retry (there is no outbound queue yet, see 3.4).
- **Rollback:** the SQLite files are left untouched on the disk. Rolling back = redeploy with the
  old `DB_URI`/`WTF_DB_URI` values. That is clean **only before the new version processes
  traffic**; afterwards the SQLite ratchets are stale, so a late rollback must run the copy command
  in reverse (Postgres → SQLite) with the app stopped. Keep the disk attached until a week of clean
  running on Postgres.
- **Rehearsal:** run the copy against a downloaded copy of the disk on a non-production Postgres,
  start a throwaway build against it **with outbound network to WhatsApp blocked**, and compare
  counts. Never start a second live process on real sessions.

---

## 2. Scalability limits today (measured where possible)

Live reading, 22 Dec 2026, from the read-only `wtf_admin_capacity` and `wtf_admin_settings` tools
(numbers computed by `multiuser/web/actions.go:840-906`):

| Measure | Value |
|---|---|
| Linked numbers / cap | 6 / 10 (`WTF_MAX_PHONES`) |
| Users / waiting | 6 / 0 |
| Go heap in use (`alloc_mb`) | 14 MB |
| Memory from OS (`sys_mb`) | 95 MB |
| Goroutines | 47 |
| Disk used | 75 MB of 1 GB |
| Instance | Render `starter`: 0.5 CPU, 512 MB (`render.yaml`, `plan: starter`) |

### 2.1 Numbers per instance and memory per session

- The process holds every number in one in-memory map behind one `RWMutex`
  (`infrastructure/whatsapp/device_manager.go:26-33`); each number is one `whatsmeow.Client` built
  in `EnsureClient` (`device_manager.go:864-929`) with auto-reconnect on (`:895`).
- **Estimate per idle number: 1–3 MB of heap.** Basis: 14 MB heap for 6 numbers plus the Fiber
  server, accounts store and caches. That puts the 512 MB instance's steady-state ceiling in the
  low hundreds of numbers, **but** the binding peak is not steady state: first pairing runs a
  history sync (protobuf blobs, decompressed, in `historySyncNotifications`, buffer 32 per client,
  whatsmeow `client.go:292`) that can take tens of MB for a busy account, and the event queue is
  2,048 events per client (`client.go:247`).
- **How to measure:** log `alloc_mb`/`sys_mb` before and 10 minutes after each new link and after
  each reconnect; the per-number cost is the slope, the history-sync peak is the max. Set
  `WTF_MAX_PHONES` to `(instance RAM × 0.6 − baseline) / (per-number steady + one concurrent
  history-sync peak)`. The readme already asks for this (`readme.md:23`); the 10 in production is
  not yet a measured number.

### 2.2 Goroutines and websocket connections per number

- **One TCP websocket to WhatsApp per connected number.** whatsmeow starts four long-lived
  goroutines per connection: the frame read pump (`socket/framesocket.go:117`), the noise socket
  reader (`socket/noisesocket.go:100`), `keepAliveLoop` and `handlerQueueLoop` (`client.go:599-600`).
  Observed: 47 goroutines for 6 numbers, i.e. ~20 baseline + ~4–5 per number. Goroutines are cheap
  (~8 KB stack); this is not a limit before thousands.
- **Plus one goroutine per inbound event that has a webhook:** messages
  (`infrastructure/whatsapp/event_message_handler.go:196-202`), receipts, deletes, label and group
  events (`event_handler.go:163,362,388,422`), each living up to 30 s. A burst of 1,000 messages is
  1,000 goroutines, each possibly holding an HTTP connection. Nothing bounds that (see 2.5).

### 2.3 The persistent disk ties us to one instance

Covered in 1.2. Additional single-instance assumptions in code that must change before a second
instance exists:

- Upload tickets in memory (`cmd/root.go:702-713`, `pkg/upload/store.go:61`).
- Browser websocket hub is a process-local map and channels (`ui/websocket/websocket.go:23-26,64`).
- Rate limiters are in memory and say so: "Enough for one instance" (`multiuser/signin/ratelimit.go:12-28`).
- Background workers (deletion resume, stale-slot sweeper every 10 min, retention hourly, Chatwoot
  retry every 30 s, scheduler every 5 s) run in every process
  (`multiuser/runtime.go:87-90,107-152`, `webhook_forward.go:1301-1302`, `usecase/schedule.go:374`).
  The scheduler already claims with a lease (`sqlite_repository.go:1755-1757`); the others do not.

### 2.4 Media storage on disk

Incoming media auto-downloads by default (`config/settings.go:57`) to `statics/media/<device>`
(`config/settings.go:41`). Retention deletes it after 24 h (`multiuser/retention/retention.go`, run
hourly, `:119-128`), which is why the disk is at 75 MB. Growth is bounded by *one day's* media, so
the risk is a busy day filling 1 GB, not slow growth. Disks grow but never shrink (Render docs).

### 2.5 Webhook delivery

- Delivery is a goroutine per event per target with **5 attempts, 1+2+4+8 s back-off**, inside a
  **30 s** context, 10 s per HTTP call (`infrastructure/whatsapp/webhook.go:44-51,77-112`;
  callers at `event_message_handler.go:196-202`).
- **No durable queue, no dead-letter.** If the receiver is down for more than ~15 s, or the process
  restarts, the event is gone; only a log line remains. (Chatwoot alone has a durable retry table,
  `chatwoot_forward_queue`, `sqlite_repository.go:3054`, `webhook_forward.go:1094-1122`. That is
  the pattern to generalise.)
- **No back-pressure:** goroutines are unbounded (2.2); a slow receiver multiplies held goroutines
  and sockets.
- **A new HTTP transport per delivery** (`webhook.go:40-48`; in multi-user mode
  `multiuser/netguard/netguard.go:155-181` via `multiuser/outbound.go:33-40`), so no keep-alive
  reuse: a TLS handshake per event.
- Minor: `defer resp.Body.Close()` inside the retry loop (`webhook.go:91`) defers closes until the
  function returns.

### 2.6 Rate limits per number and per API key

- **None on sending.** `wrapSendMessage` calls `client.SendMessage` directly (`usecase/send.go:204-205`).
  Limiters exist only for sign-in, passkey login and ownership challenges
  (`multiuser/runtime.go:349`, `multiuser/web/signin.go:61`, `multiuser/web/ownership_challenge.go:83-85`,
  `multiuser/signin/handler.go:134-136`).
- API keys belong to a user, not a number, and carry no scope or quota
  (`multiuser/store/store.go:113-121`). A key can send from every number its user owns, at any rate.
  Volume is the main driver of WhatsApp bans (section 5), so this is the most important missing
  limit.

### 2.7 Global locks

- `DeviceManager.mu` (`device_manager.go:27`), taken for writes on add/remove/ensure
  (`:50,294,566,839,933`); `getDeviceByJID` is a linear scan under the read lock (`:117-133`) on
  every event via `CurrentInstanceFor` (`:97-115`). Fine at hundreds; an index by JID is a small fix.
- `globalStateMu` (`infrastructure/whatsapp/init.go:28,151`).
- 256-way sharded contact mutexes for Chatwoot (`webhook_forward.go:53,91`): fine.
- **The real global lock is SQLite's single writer per file** (1.2).

### 2.8 Restart and deploy

- On SIGTERM the server stops HTTP, stops the scheduler and closes chat storage
  (`cmd/rest.go:250-278`). It **does not disconnect whatsmeow clients, wait for webhook goroutines,
  or drain whatsmeow's event queues.** In-flight webhooks (up to 30 s each) are killed; Render
  sends SIGTERM and then kills.
- On boot, numbers reconnect **one at a time** after a 2 s sleep (`ui/rest/helpers/common.go:13-26`).
  No storm at 6 numbers; at a few hundred, the last number comes back minutes after the first.
  Better: bounded concurrency (e.g. 8) with jitter.
- Messages received while disconnected are re-delivered by WhatsApp on reconnect, so the loss on a
  deploy is **outbound API calls during the gap** (they error) and **in-flight webhooks**.

---

## 3. What needs redesigning

Order is the order to build them. Effort: S ≤ 3 days, M ≈ 1–2 weeks, L ≈ 3+ weeks.

### 3.1 Graceful shutdown and staggered reconnect — S (do now)

Why: fixes the deploy losses in 2.8 at no cost. Disconnect all clients on SIGTERM after HTTP stops,
wait (bounded) for webhook goroutines via a `sync.WaitGroup`, reconnect with a small worker pool.
Raise `plan` to the 2 GB instance and set `WTF_MAX_PHONES` from the 2.1 measurement.

### 3.2 Postgres for all four stores — M

Section 1. Do the `ReserveOwner` and scheduled-send locking fixes in the same change.

### 3.3 Media and uploads to object storage — S–M

Why: the last thing on the disk. Write downloaded media to an S3-compatible bucket keyed
`<device>/<message id>`, serve via short-lived signed URLs (the webhook payload carries a path
today, `docs/webhook-payload.md`), and let a bucket lifecycle rule replace the retention worker's
file deletion. Move upload tickets to Postgres. Cloudflare R2 has no egress fees, which matters
because webhooks hand media URLs to other services. Render has no object store of its own.
After this, detach the disk (Render keeps the last snapshot).

### 3.4 Durable outbound queue and inbound event log — M

Why: today an API send is synchronous and fails if the number is mid-reconnect; an inbound event
lives only in a goroutine.
- `inbound_events(id, device_id, kind, payload jsonb, received_at)`: written by the event handler
  before anything else; the single source for webhooks, Chatwoot and the UI.
- `outbound_messages(id, device_id, api_key_id, idempotency_key, payload, status, attempts,
  next_attempt_at, wa_message_id, error)`: the API inserts and returns `202` with an id (or waits
  up to N seconds for the result, to keep today's synchronous contract for existing callers); the
  worker that owns the number drains it with `FOR UPDATE SKIP LOCKED`. An `Idempotency-Key` header
  stops double sends on client retry. The scheduler becomes a producer into this table.

### 3.5 Webhook fan-out with retries and dead-lettering — M (with 3.4)

`webhook_deliveries(event_id, target_url, attempt, next_attempt_at, status, last_status_code,
last_error)`. A bounded dispatcher pool (e.g. 32 workers per instance, per-target concurrency cap of
4) with exponential back-off for 24 h, then `dead`. One shared `http.Client` per (netguard options),
so keep-alive works. Owner-facing: "deliveries failing" count on the number's page, a replay
button and an MCP tool (`wtf_webhook_deliveries`, read + replay). Same table replaces the Chatwoot
retry queue.

### 3.6 Sessions pinned to workers; sharding by lease — L

Why: the only way to more than one instance (WhatsApp allows one live connection per session).
- `device_leases(device_id pk, worker_id, expires_at)`: a worker claims numbers up to its capacity
  (`WTF_WORKER_MAX_PHONES`), renews every 10 s, lease 30 s. Connecting requires holding the lease;
  losing it means disconnect immediately (fencing token checked before each whatsmeow write).
- **Zero-downtime deploys:** the new worker starts, old worker gets SIGTERM, releases leases on
  shutdown (3.1), new workers pick them up: a few seconds' gap per number instead of a full restart.
- API tier becomes stateless (any instance), talks to numbers only through `outbound_messages` and
  reads from `inbound_events`, so it never needs to know which worker holds a socket. Live UI
  updates via Postgres `LISTEN/NOTIFY` (or Render Key Value pub/sub if `NOTIFY` volume grows).
- Background jobs (retention, sweeper, deletion resume) run once via `pg_try_advisory_lock`.
- Render: one web service (API) with N instances, and one private/background worker service for
  sockets. Note Render lists horizontal **autoscaling** only on Pro workspaces and above; a fixed
  instance count is configured in `render.yaml` (verify on the current workspace tier).

### 3.7 Multi-tenant isolation, limits and quotas — M

- API keys gain optional **number scopes** (`api_key_devices`) and a **rate limit** per key.
- **Per-number send limits** enforced in the outbound worker: messages per minute, new-contact
  messages per day, burst; defaults conservative, overridable per user by an admin. Rate state in
  Postgres (or Key Value) so it holds across instances.
- **Quotas per user:** numbers (exists: `users.max_devices`, `store.go:59`, hard max 20,
  `store/users.go:266`), messages/day, webhook targets, media bytes.
- Every query keeps device scope (AGENTS.md "Cross-layer contracts"); add row-level `owner_id` on
  the new queue tables so a missed scope check cannot leak across users.

### 3.8 Observability — S, ongoing from step 1

There is no metrics endpoint (only `/health`, `cmd/rest.go:99`, and the admin memory readout).
Add Prometheus-format `/metrics` behind admin auth: per-number connection state, reconnects,
send success/failure by error code (463 reach-out timelock, etc.), queue depths and ages, webhook
success rate and latency per target, history-sync durations, heap and goroutines. Structured logs
with `device_id`, `user_id`, `event_id`. Alerts: number disconnected > 5 min, webhook dead-letters,
heap > 70 %.

---

## 4. User growth: what blocks "more users" today

| Blocker | Where | Change |
|---|---|---|
| Sign-up closed | `WTF_SIGNUP_OPEN=false` (`render.yaml`) | Keep closed until 3.1 + 3.7; then open with the waitlist |
| Server cap 10 numbers, not measured | `WTF_MAX_PHONES` (`render.yaml`, `multiuser/config_capacity.go:17-35`); sign-up goes to the waitlist when full (`multiuser/capacity/capacity.go:46-57`) | Measure (2.1), raise; after 3.6, the cap becomes the sum of workers' capacities and is derived, not typed |
| 2 numbers per user by default | `WTF_DEFAULT_MAX_DEVICES=2` (`render.yaml`), hard max 20 (`multiuser/store/users.go:266`) | Fine; becomes part of plan/quota (3.7) |
| Linking is a per-user + global count in one insert | `store/owners.go:105-111` | Advisory lock under Postgres (1.4) |
| Unscanned links hold a slot up to an hour | `readme.md:23`, sweeper every 10 min (`multiuser/runtime.go:90`) | Shorten to 10–15 min when the server is near full |
| Waitlist approval is manual | `wtf_admin_waitlist_decide` | Auto-admit from the waitlist while capacity > 10 % free |
| Sign-in links sent from one service number | `wtf_admin_settings` (signin number connected) | That number is a single point of failure and a ban risk at volume: add a second sign-in number and passkeys-first sign-in |

---

## 5. Risks

**WhatsApp's rules and ban risk.** WTF drives personal/Business-app numbers through the unofficial
multi-device protocol (whatsmeow). That is outside WhatsApp's terms; numbers can be restricted or
banned, and the 463 "reach-out timelock" already surfaces in code (`usecase/send.go:201-203`).
Risk grows with volume, cold outreach, identical messages and many numbers from one IP. Mitigations:
per-number limits (3.7), warm-up limits for new numbers, discourage bulk use in the terms of use, and
for any project whose sends are high-volume or marketing, use the official WhatsApp Cloud API
instead of WTF. All outbound traffic currently leaves from one Render egress IP range;
`WHATSAPP_PROXY` exists (`device_manager.go:888-893`) if per-shard egress is ever needed.

**Pairing and session churn.** Each re-pair costs a QR scan by the number's owner and a history
sync. Causes: the store being lost or rolled back (disk snapshot restore = stale ratchets), two
processes on one session, phone offline ~14 days. The migration (1.3) and leasing (3.6) are exactly
where this risk concentrates: test both against a disposable number before touching real ones.

**Cost.** See the summary table. Object storage is cheaper than disk ($0.015/GB-month on R2 vs
$0.25 on Render disk) and has no single-instance tie. Postgres storage is $0.30/GB; with 24 h
retention, data stays in single-digit GB for hundreds of numbers (estimate; measure the
`messages` table size per number per day after 2.).

**Migration risk.** The copy must happen with the app stopped (1.3). Rehearse on a disk copy with
WhatsApp unreachable. Keep the disk for a week as the rollback.

---

## 6. Plan of work

Each phase ships on its own and leaves production better than before.

**Phase 1 — Head-room (S, ~3 days):** 3.1 graceful shutdown + staggered reconnect; shared webhook
HTTP client; bounded webhook goroutines; `/metrics` (3.8); measure per-number memory; plan → 2 GB;
set `WTF_MAX_PHONES` from the measurement.

**Phase 2 — Postgres (M, ~1.5 weeks):** `pkg/db` dialect layer; Postgres migrations for chat
storage, accounts, OAuth; `ReserveOwner` advisory lock; scheduled-send `SKIP LOCKED`; copy
command; tests against both engines; rehearsal; cut-over in a 10-minute window; disk kept.

**Phase 3 — Off the disk (S–M, ~1 week):** media and uploads to object storage; upload tickets
in Postgres; retention via bucket lifecycle; detach disk after a clean week.

**Phase 4 — Durable pipeline (M, ~2 weeks):** `inbound_events`, `outbound_messages` with
idempotency, `webhook_deliveries` with dead-letter and replay (UI + MCP); per-number and per-key
rate limits; scoped API keys.

**Phase 5 — Scale out (L, ~2–3 weeks):** device leases with fencing, worker/API split, single-run
background jobs, `LISTEN/NOTIFY` for the UI, two workers on Render, zero-downtime deploy test with
a disposable number.

### Review focus (failure modes no phase's happy path covers)

1. Two link requests at once when one slot is left (Postgres race in `ReserveOwner`).
2. A deploy during a history sync (half-written history; must resume, not duplicate).
3. A webhook receiver down for hours (dead-letter, not memory growth).
4. A worker that loses its lease but keeps its socket (fencing must stop it writing keys).
5. A client retrying a send after a timeout (idempotency key must prevent a double send).

---

## Decisions for Ari

1. **Postgres:** move all four stores to one Render Postgres (~$19/month to start)? **Yes / No**
2. **Instance size now:** raise the web service from starter (512 MB, $7) to 2 GB ($25) in Phase 1? **Yes / No**
3. **Object storage:** use Cloudflare R2 (no egress fees, new account) rather than AWS S3 for media? **Yes / No**
4. **Send limits:** enforce default per-number send limits (which may slow some existing projects' bursts)? **Yes / No**
5. **Async sends:** allow the send API to return `202` + id for new callers, keeping the synchronous reply for existing ones? **Yes / No**
6. **Chat history at cut-over:** accept losing up to 24 h of stored chat history (not sessions) during the Postgres copy to shorten downtime? **Yes / No**
7. **Scale-out (Phase 5):** commit to the worker/lease redesign now, or stop after Phase 4 and stay on one larger instance until numbers exceed ~200? **Now / Later**
8. **High-volume projects:** move any project that does bulk or marketing sends to the official WhatsApp Cloud API instead of WTF? **Yes / No**
