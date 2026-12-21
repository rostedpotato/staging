# Staging Self-Service Platform

Lightweight web UI to make staging self-service for engineering (dev/QA).
Built for an already-busy Ubuntu 18.04 GCP host, so the stack is intentionally
tiny: **one Go binary + SQLite + server-rendered HTML** (no Node/React build,
no separate DB server).

This repository is built in 5 phases (see `../staging_self_service_platform_planning.txt`, section 37).
**All 5 phases are implemented.**

## Phase 1 — read-only dashboard

- Discovers staging **slots** by reading `/data/app/agent-*`.
- Shows, per slot: each service's health and the **version + commit actually
  running** (from its own `/actuator/info` `build.version`, e.g.
  `v3.17.0-252c29e434`, or WBO's `details.json`), the public **domains**
  (parsed from nginx `sites-enabled`), and, if MinIO is configured for the env,
  a dropdown of every uploaded **Agent** build (see `/admin/production`).
  There is no slot-level branch/commit: the services are separate repos/jars.
- Read-only: the dashboard itself never changes anything on staging (deploys
  and env stop/start are separate features, see below).

## Env power — stop idle envs (admin only, `/admin/envs`)

- **Stop / Start** buttons run `docker compose -p <project> stop|start` for the
  whole env (the project name is read from the containers' compose labels, so no
  directory or project name is configured). Never `down`, never `-v`: containers
  stay, so data and Jenkins' `docker restart` keep working.
- An env stopped on purpose shows grey **stopped**, not red down. WBO is served
  by nginx and keeps being checked. Stop is refused while the env is booked or a
  platform deployment is running; deploying watersheep/fisherman to a stopped
  env is refused (WBO is allowed).
- **Automatic stop/start** (toggle on the same page, default OFF), for staging
  and automation envs alike:
  - an env with no booking gets a **15 min** stop countdown after its last
    booking ended (or after auto was switched on / the env was started);
  - it is stopped only if **no booking begins within 30 min** after that
    moment; a new booking in that window cancels the countdown;
  - a stopped env is started **15 min before** its next booking (at once if a
    booking is already running);
  - a running platform deployment delays the stop; a failed action is retried
    after 10 min; actions are audited as user `auto-power`.
  - Countdowns are shown on dashboard cards and on `/admin/envs`.
- Deploys started directly in Jenkins are invisible to the platform.

## Phase 2 — auth, RBAC, audit

- **Login required** for the dashboard and API. Accounts use a **username and
  password** — there is no Google/SSO integration.
- **Accounts are admin-provisioned**: signing in never creates an account.
  - On first-ever run (zero users in the DB), the platform creates a
    bootstrap `admin` account with a random password, printed once to the
    server log.
  - After that, an admin creates every other account on `/admin/users`
    (username + optional name + role). A random temporary password is
    generated and shown **once** on screen for the admin to hand out.
- **Mandatory password reset**: every new/reset account is flagged
  `must_reset_password`. The user is forced to `/reset-password` before they
  can use anything else (min 8 characters).
- Admins can **reset any user's password** at any time (`Reset password`
  button on `/admin/users`), which generates a fresh temp password and forces
  the reset flow again.
- Passwords are hashed with **bcrypt** (`golang.org/x/crypto/bcrypt`).
- **RBAC**: roles (`engineering`/`admin`) are set when the account is created
  and managed afterwards in `/admin/users`.
- **Audit log** of privileged actions at `/audit` (admin only): `LOGIN`,
  `LOGOUT`, `CREATE_USER`, `SET_ROLE`, `SET_STATUS`, `RESET_PASSWORD`,
  `SET_OWN_PASSWORD`.
- State is stored in **SQLite** (pure-Go driver, no CGO) at `dbPath`.

## Run with Docker (recommended — this is how it's meant to be deployed)

The host's own Node/Python are too old, so the platform always runs inside a
container. Everything it needs (Go binary, SQLite, bcrypt) is self-contained
in the image; no host dependencies besides Docker itself.

### Deploy to the staging server

```sh
# On the staging server, inside this platform/ directory:
cp config.example.json config.json     # edit paths/deploy/jenkins as needed
docker compose up -d --build
docker compose logs -f staging-platform   # watch for the bootstrap admin password
```

On first run with an empty database the log prints a one-time bootstrap
`admin` username/password — copy it immediately, log in, and set your own
password (you'll be forced to). See "First run / access" in the Runbook below.

To ship a pre-built image instead of building on the server:

```sh
# On a machine with Docker (e.g. this laptop):
docker build -t staging-platform:latest .
docker save staging-platform:latest | gzip > staging-platform.tar.gz
scp staging-platform.tar.gz user@staging-host:/path/

# On the staging server:
gunzip -c staging-platform.tar.gz | docker load
docker compose up -d   # uses the loaded image (comment out `build: .` in
                        # docker-compose.yml, or run: docker compose up -d --no-build)
```

### What gets mounted (read-only where possible)

- `./config.json` → `/app/config.json` (ro) — your configuration.
- `./data` → `/app/data` — **persistent** SQLite DB (users, bookings,
  deployments, audit). Back this directory up.
- `/var/run/docker.sock` (read-write) — `docker ps`/`inspect` for slot status,
  and `docker compose stop|start` for the env power page.
- `/data/app` (ro) — slot dirs (`.env` for the first inventory seed, nginx
  `root` mapping for WBO).
- `/etc/nginx/sites-enabled` + `sites-available` (ro) — domain mappings per slot.
- Optional: a host backup directory → `/app/backup` (see [Backup](#backup)).

Resource limits are kept low (192 MB / 1 CPU, `GOMAXPROCS=1`) since the host is busy.
A `healthcheck` hits `/healthz` so `docker compose ps` shows real status.

### Updating

```sh
git pull   # or copy the new source
docker compose up -d --build   # rebuilds the image, restarts the container
```
The SQLite DB in `./data` persists across rebuilds/restarts.

## Run locally (for development)

Requires Go 1.21+, plus `docker` and `git` on PATH for discovery.

```sh
cp config.example.json config.json
go run . -config config.json
```

## Configuration (`config.json`)

| key | meaning |
|-----|---------|
| `listen` | HTTP listen address (default `:8088`) |
| `discovery.appRoot` | dir holding `agent-<slot>` folders |
| `discovery.slotDirPrefix` | slot folder prefix (`agent-`) |
| `discovery.nginxSitesDir` | nginx sites-enabled dir for domains |
| `discovery.services` | deployable service names per slot |
| `discovery.statusSeconds` | status check interval, also the dashboard auto-refresh (default 120) |
| `backup.dir` | directory (inside the container) for the automatic DB backup; empty = off |
| `backup.intervalHours` | hours between backups (default 24) |
| `api.keys` | static API keys for the read-only `/api/v1` (see [REST API](#rest-api-apiv1)) |
| `hiddenSlots` | slot names to hide (legacy/dead) |

## Env discovery and status checks

Two separate jobs:

| | Discovery (which envs exist, which ports) | Status (up/down) |
|---|---|---|
| How | `docker ps` on staging (local) and on staging-automation (`ssh parkee@<automation.host>`) | `GET http://<host>:<port>/actuator/info` per service |
| When | Only when an admin presses **Run discovery** on `/admin/discovery` | Automatically every `discovery.statusSeconds` (default 120) |
| Result | A draft the admin reviews, then **Save** or **Discard** | Shown on the dashboard |

- Saved envs live in the `environments` table. Envs no longer found are
  marked `missing` (never deleted, so booking/deploy history keeps its names)
  and drop out of the dashboard, booking and deploy lists.
- If one server can't be reached during discovery, its envs are left as they
  are; they are never marked missing because of a failed connection.
- On first start with an empty table, the inventory is seeded from
  `/data/app/agent-*/.env` (`WATERSHEEP_PORT`/`FISHERMAN_PORT`) and
  `automation.slots`, so the dashboard isn't empty before the first run.
- Deploys to automation envs use the `deploy-*-automation` Jenkins jobs and
  skip the deploy booking check.

### SSH to staging-automation

```json
"automation": {
  "host": "10.20.3.142",
  "containerInfix": "automation-",
  "ssh": { "user": "parkee", "port": 22, "keyPath": "/app/secrets/automation_key" }
}
```

- The platform runs the system `ssh` client (installed in the image) with
  `BatchMode=yes`, so it never prompts; a missing/wrong key shows up as an
  error on the discovery page.
- `keyPath` is the private key **file** that can `ssh parkee@10.20.3.142`
  from the staging server. `docker-compose.yml` mounts
  `/home/parkee/.ssh/id_rsa` there read-only; change the left side if your
  key has a different name (e.g. `id_ed25519`). Never put key contents in
  `config.json`.
- The automation server's host key is learned on the first connection and
  pinned in `data/known_hosts`; if it ever changes, discovery fails until
  that file is removed.
- Containers on that server are named `<service>-automation-<env>`
  (`containerInfix`). Other containers (kafka, postgres, ...) are ignored.

## Endpoints

- `GET /` — HTML dashboard
- `GET /logs` — on-demand container log viewer (`watersheep` / `fisherman`), plus `/logs/stream` (SSE live tail) and `/logs/download`
- `GET /api/slots` — JSON of the same data (login session)
- `GET /healthz` — liveness
- `GET /api/v1/...` — machine-facing JSON API (API key), see below
- `GET /api/docs` — interactive API docs; `GET /api/openapi.yaml` — the spec

## REST API (`/api/v1`)

A read-only JSON API for other systems (reports, BI, scripts). It is
separate from the browser UI: it accepts **only** an API key, never the login
cookie, and always answers JSON (no redirects).

> Full reference for API users, with usage scenarios: [`API.md`](API.md).

| Endpoint | Scope | What |
|---|---|---|
| `GET /api/v1/bookings?from=&to=` | `bookings:read` | bookings overlapping a time range |

Query parameters of `/api/v1/bookings`:

| param | notes |
|---|---|
| `from`, `to` | **required**. `YYYY-MM-DD` (whole day, WIB) or RFC3339. A date `to` includes that whole day. `to` must be after `from`, at most 366 days apart |
| `slot` | optional, one env, e.g. `development-04` |
| `status` | optional: `active`, `expired`, `released`, `overridden` |
| `limit`, `offset` | paging; default 100, max 500 |

A booking is returned when its window **overlaps** the range, so one that
started before `from` and is still running is included. Results are ordered by
start time. Times are RFC3339 in WIB (`+07:00`); `effectiveEnd` is the release
time when a booking was released early.

```sh
curl -H "Authorization: Bearer $API_KEY" \
  "http://HOST:8088/api/v1/bookings?from=2026-10-01&to=2026-10-31&limit=50"
```

In a timestamp, encode `+` as `%2B`
(`from=2026-10-01T08:00:00%2B07:00`). Errors look like
`{"error":{"code":"unauthorized","message":"..."}}` with status 400 / 401 /
403 / 404 / 405 / 500.

### Docs

`/api/docs` (Swagger UI, with an **Authorize** button for the key) and
`/api/openapi.yaml` are public and need no key; they contain no data. The
assets are embedded in the binary, so they work without internet access.

### Issuing an API key

Keys live in `config.json` as **SHA-256 hashes** — the raw key is never stored,
so a leaked config does not reveal it. Create one key per consumer:

```sh
KEY=$(openssl rand -hex 32)
echo "give to the consumer: $KEY"
echo "hash for config.json:  sha256:$(printf %s "$KEY" | sha256sum | cut -d' ' -f1)"
```

```json
"api": {
  "keys": [
    { "name": "reporting-bi", "hash": "sha256:<64 hex chars>", "scopes": ["bookings:read"] }
  ]
}
```

- `name` is for logs only (each request logs `api: key="<name>" ...`); it must
  be unique. `scopes` limits what the key may call and must not be empty.
- A malformed entry (bad hash, duplicate name/hash, no scopes) stops the
  server at startup with a clear message instead of failing silently.
- Restart the platform after editing `config.json`.
- **Rotate** without downtime: add the new key, move the consumer over, then
  delete the old entry. **Revoke**: delete the entry and restart.
- Send the key only over HTTPS (or a trusted network); it is a bearer secret.

## Phase 3 — booking per slot

- `/bookings`: book a slot for a time window; name, team, and purpose are required. Booking views show name and team, while the API also returns the account username.
- Overlap is rejected transactionally; owner can release, admin can override.
- Bookings auto-expire; the dashboard shows `booked`/`available` per slot.

## Phase 4 — deploy via Jenkins

- `/deploy`: pick service (ws/fs/wbo) + slot + branch **or** tag, one-click deploy.
- Triggers the matching Jenkins job (`deploy-ws/fs/wbo`) via
  `buildWithParameters`, then tracks queue → build → result.
- One active deploy per slot (transactional lock); optional `requireBooking`
  blocks deploying without/over someone else's booking.
- `/deployments` history + `/deployments/<id>` detail with **live console log**
  streamed over SSE.
- Configure under `deploy` in `config.json`. `jenkinsToken` is a **secret** —
  request a platform-specific token and enable with `deploy.enabled: true`.

## Phase 5 — admin, rollback, hardening

- **Manual user management in-app** (`/admin/users`): admins **create every
  account** here (email + name + role) — signing in never creates or changes
  an account. Only the very first login ever (bootstrap, no admin exists yet)
  is allowed without a pre-created account.
  Guards: cannot demote/disable the last admin, cannot disable yourself,
  duplicate emails and disallowed domains are rejected.
- **Slot management** (`/admin/slots`): hide/show slots (legacy/dead) — hidden
  slots disappear from dashboard, booking, and deploy.
- **Controlled rollback** (admin only): from a finished deployment, redeploy the
  previous successful ref for that slot+service via Jenkins.
- **Searchable audit log** (`/audit?q=`).

## Runbook (operations & troubleshooting)

### First run / access
- On first start with an empty database, the platform prints a bootstrap
  **admin** account (`username: admin`, random password) to the server log.
  Log in with it, then set your own password (mandatory).
- From then on, create every other teammate's account on `/admin/users`
  (username + role). A temp password is shown once — hand it out securely.
  They cannot log in before their account is created.
- Locked out (no admin, e.g. everyone disabled)? Stop the app and, in the
  SQLite DB, re-enable an admin directly:
  `UPDATE users SET role='admin', status='active' WHERE username='admin';`
  (Passwords are bcrypt-hashed; to reset one without the UI, use `ResetPassword`
  from a small Go script, or delete the row and restart with 0 users to
  re-trigger bootstrap.)

### Common issues
- **Login denied: invalid username or password** — either wrong credentials,
  the account doesn't exist yet (ask an admin to create it on `/admin/users`),
  or the account is disabled.
- **Stuck on /reset-password** — expected after account creation or an admin
  password reset; set a new password (min 8 chars) to proceed.
- **Dashboard shows no slots** — check `discovery.appRoot` and that the container
  mounts `/data/app` (read-only). Verify `docker ps` works for the app user.
- **Deploy fails immediately** — `deploy.enabled` false, or missing
  `jenkinsURL`/`jenkinsToken`. Check the deployment detail page for the error and
  `/audit` for the DEPLOY entry.
- **"a deployment is already in progress for this slot"** — a slot lock is held.
  It clears when the build finishes; check `/deployments` for the active one.
- **Deploy blocked by booking** — the slot is booked by someone else (or you have
  no booking and `requireBooking` is on). Applies to staging and automation
  envs alike. See `/bookings`.
- **Deploy refused: "this env is stopped"** — an admin (or auto power) stopped
  the env; start it on `/admin/envs` first. Only WBO can deploy while stopped.
- **Stuck deployment** — the watcher times out after 60 min and marks it
  `error`, releasing the lock.

### Rotating the Jenkins token
Update `deploy.jenkinsToken` in `config.json` and restart. The token is a secret;
never commit it. The token in `deploy-to-staging.md` is leaked — rotate it.

### Backup
The SQLite DB at `dbPath` holds everything (users, bookings, deployments,
audit, env config incl. MinIO keys). The app backs it up by itself:

1. Pick a host directory **outside** `./data` (ideally another disk).
2. In `docker-compose.yml`, un-comment `- <HOST_BACKUP_DIR>:/app/backup` and
   replace `<HOST_BACKUP_DIR>` with that directory.
3. In `config.json` set `"backup": {"dir": "/app/backup", "intervalHours": 24}`.
4. `docker compose up -d --build`. The log shows `backup: every 24h0m0s to
   /app/backup`, then about a minute later `backup: wrote /app/backup/platform-backup.db`.

Only **one** backup is kept (`platform-backup.db`, replaced each run). It is
taken with SQLite `VACUUM INTO`, so it is consistent even while the app is
running. A failed run logs `backup: FAILED: ...` and keeps the previous file.
The file is `0600` (it contains password hashes and MinIO keys).

**Restore:** stop the container, copy `platform-backup.db` over
`data/platform.db`, delete `data/platform.db-wal` and `data/platform.db-shm`
if present, start again.

### Logs
The platform logs to stdout (`docker compose logs staging-platform`). Business
history lives in the DB and is visible under `/deployments` and `/audit`.
Service container logs (`watersheep` and `fisherman`) are available on `/logs`
(and via the `logs` links on dashboard cards) directly via on-demand
`docker logs` (local socket for staging, SSH for automation) with **no log
storage** in the DB or on disk, bounded output (`2 MiB` snapshot limit, 10 min
max live SSE stream, and concurrency caps).
# parkee-agent-staging-deployment
