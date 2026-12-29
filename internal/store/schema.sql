-- Phase 2 schema. Applied idempotently on startup.

-- Accounts use a username + password (not email/SSO). Admins provision every
-- account with a random generated password; the user must set their own
-- password on first login (must_reset_password).
CREATE TABLE IF NOT EXISTS users (
    id                  INTEGER PRIMARY KEY AUTOINCREMENT,
    username            TEXT NOT NULL UNIQUE,
    name                TEXT NOT NULL DEFAULT '',
    password_hash       TEXT NOT NULL DEFAULT '',
    must_reset_password INTEGER NOT NULL DEFAULT 1, -- 1 = must change password before use
    role                TEXT NOT NULL DEFAULT 'engineering', -- engineering | admin
    status              TEXT NOT NULL DEFAULT 'active',      -- active | disabled
    created_at          TEXT NOT NULL,
    last_login          TEXT
);

CREATE TABLE IF NOT EXISTS sessions (
    id          TEXT PRIMARY KEY,        -- random token (also the cookie value)
    user_id     INTEGER NOT NULL REFERENCES users(id),
    created_at  TEXT NOT NULL,
    expires_at  TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_sessions_user ON sessions(user_id);

CREATE TABLE IF NOT EXISTS audit_logs (
    id            INTEGER PRIMARY KEY AUTOINCREMENT,
    user_id       INTEGER REFERENCES users(id),
    actor_username TEXT NOT NULL DEFAULT '',
    action        TEXT NOT NULL,
    resource_type TEXT NOT NULL DEFAULT '',
    resource_id   TEXT NOT NULL DEFAULT '',
    metadata      TEXT NOT NULL DEFAULT '', -- JSON blob
    created_at    TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_audit_created ON audit_logs(created_at);

-- Phase 3: per-slot bookings/reservations.
CREATE TABLE IF NOT EXISTS reservations (
    id           INTEGER PRIMARY KEY AUTOINCREMENT,
    slot         TEXT NOT NULL,
    user_id      INTEGER NOT NULL REFERENCES users(id),
    username     TEXT NOT NULL DEFAULT '',
    name         TEXT NOT NULL DEFAULT '',
    team         TEXT NOT NULL DEFAULT '',
    purpose      TEXT NOT NULL DEFAULT '',
    linear_url   TEXT NOT NULL DEFAULT '', -- required for new bookings; old rows may be blank
    start_time   TEXT NOT NULL,
    end_time     TEXT NOT NULL,
    status       TEXT NOT NULL DEFAULT 'active', -- active | released | expired | overridden
    created_at   TEXT NOT NULL,
    released_at  TEXT
);
CREATE INDEX IF NOT EXISTS idx_res_slot   ON reservations(slot);
CREATE INDEX IF NOT EXISTS idx_res_status ON reservations(status);
-- The dashboard reads both of these on every load; without them they scan the
-- whole booking history. Window query (ListHistory): only recent rows match
-- end_time > ?. Last end per slot (LastBookingEnds): answered from the index.
CREATE INDEX IF NOT EXISTS idx_res_window ON reservations(end_time, start_time);
CREATE INDEX IF NOT EXISTS idx_res_ends   ON reservations(slot, status, released_at, end_time);
-- Fast lookup for overlap checks on active bookings of a slot.
CREATE INDEX IF NOT EXISTS idx_res_active ON reservations(slot, status, start_time, end_time);

-- A reservation may have several active (pending or approved) co-owners at a
-- time, up to maxCollaboratorsPerReservation (see collaborators.go); past
-- requests (rejected/revoked) are kept as separate rows for history/audit
-- instead of being overwritten.
CREATE TABLE IF NOT EXISTS reservation_collaborators (
    id             INTEGER PRIMARY KEY AUTOINCREMENT,
    reservation_id INTEGER NOT NULL REFERENCES reservations(id),
    user_id        INTEGER NOT NULL REFERENCES users(id),
    username       TEXT NOT NULL DEFAULT '',
    name           TEXT NOT NULL DEFAULT '',
    team           TEXT NOT NULL DEFAULT '',
    linear_url     TEXT NOT NULL DEFAULT '', -- required for new requests; old rows may be blank
    status         TEXT NOT NULL DEFAULT 'pending', -- pending | approved | rejected | revoked
    requested_at   TEXT NOT NULL,
    decided_at     TEXT,
    decided_by     INTEGER REFERENCES users(id)
);
CREATE INDEX IF NOT EXISTS idx_resc_reservation ON reservation_collaborators(reservation_id);
CREATE INDEX IF NOT EXISTS idx_resc_user        ON reservation_collaborators(user_id);

-- Phase 4: deployments triggered via Jenkins.
CREATE TABLE IF NOT EXISTS deployments (
    id            INTEGER PRIMARY KEY AUTOINCREMENT,
    slot          TEXT NOT NULL,
    service       TEXT NOT NULL,               -- ws | fs | wbo
    ref_type      TEXT NOT NULL,               -- branch | tag
    ref           TEXT NOT NULL,               -- branch name or tag
    user_id       INTEGER NOT NULL REFERENCES users(id),
    username      TEXT NOT NULL DEFAULT '',
    status        TEXT NOT NULL DEFAULT 'queued', -- queued|running|success|failed|error
    jenkins_job   TEXT NOT NULL DEFAULT '',
    queue_url     TEXT NOT NULL DEFAULT '',     -- Jenkins queue item API URL
    build_number  INTEGER,                      -- resolved once the build starts
    build_url     TEXT NOT NULL DEFAULT '',
    error_message TEXT NOT NULL DEFAULT '',
    created_at    TEXT NOT NULL,
    started_at    TEXT,
    finished_at   TEXT
);
CREATE INDEX IF NOT EXISTS idx_dep_slot    ON deployments(slot);
CREATE INDEX IF NOT EXISTS idx_dep_status  ON deployments(status);
CREATE INDEX IF NOT EXISTS idx_dep_created ON deployments(created_at);

-- Deploy console log lines, streamed to the UI via SSE.
CREATE TABLE IF NOT EXISTS deployment_logs (
    id            INTEGER PRIMARY KEY AUTOINCREMENT,
    deployment_id INTEGER NOT NULL REFERENCES deployments(id),
    seq           INTEGER NOT NULL,            -- ordering within a deployment
    line          TEXT NOT NULL,
    created_at    TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_deplog ON deployment_logs(deployment_id, seq);

-- One active deployment per slot: enforces the deploy lock.
CREATE TABLE IF NOT EXISTS slot_locks (
    slot          TEXT PRIMARY KEY,
    deployment_id INTEGER NOT NULL,
    locked_at     TEXT NOT NULL
);

-- Phase 5: per-slot admin settings (visibility/bookability), managed in-app.
CREATE TABLE IF NOT EXISTS slot_settings (
    slot     TEXT PRIMARY KEY,
    hidden   INTEGER NOT NULL DEFAULT 0,  -- hide from dashboard/booking/deploy
    note     TEXT NOT NULL DEFAULT ''
);

-- Env inventory, written only when an admin saves a reviewed discovery run.
-- Rows are never deleted (bookings/deployments reference env names); envs no
-- longer found are marked status='missing'.
CREATE TABLE IF NOT EXISTS environments (
    name       TEXT PRIMARY KEY,               -- e.g. development-09, 0vt
    server     TEXT NOT NULL,                  -- staging | automation
    ports      TEXT NOT NULL DEFAULT '{}',     -- JSON {"watersheep":9020,...}
    status     TEXT NOT NULL DEFAULT 'active', -- active | missing
    -- What the platform wants: 'stopped' = watersheep/fisherman were switched
    -- off on purpose (idle env), so it is shown grey instead of red "down".
    -- Existing databases get this column from Open() (ensureColumn).
    desired_state TEXT NOT NULL DEFAULT 'running', -- running | stopped
    desired_changed_at TEXT NOT NULL DEFAULT '',   -- when desired_state last changed
    -- Health-check URLs for a "production"-server env (see store.ServerProduction):
    -- JSON {"watersheep":"http://...","fisherman":"http://...","wbo":"https://.../details.json"}.
    -- Admin-managed via /admin/production (no docker/SSH discovery for these).
    -- Existing DBs get this column from Open() (ensureColumn).
    probe_urls TEXT NOT NULL DEFAULT '{}',
    -- Raw-log-text fetch URLs, keyed by service name, for a service whose
    -- logs this platform can't read via `docker logs` (any category) - see
    -- /admin/production's "Log URL" field and discovery.FetchHTTPLogTail.
    -- Existing DBs get this column from Open() (ensureColumn).
    log_urls TEXT NOT NULL DEFAULT '{}',
    -- Absolute log file paths on a host reached over SSH (password auth, see
    -- config.Production.SSH), keyed by service name, for a service with no
    -- HTTP log endpoint at all (e.g. "0eu"'s plain systemd services writing
    -- to /var/log/...). See /admin/production's "Log Path (SSH)" field and
    -- discovery.FetchSSHLogTail. Existing DBs get this column from Open()
    -- (ensureColumn).
    log_ssh_paths TEXT NOT NULL DEFAULT '{}',
    -- MinIO credentials used to list Agent versions (the "parkee-agent" zip
    -- archives uploaded by deploy.sh, under bucket agent-parkee-app/agent/
    -- on this env's own MinIO instance - every env has its own, different
    -- endpoint/credentials). JSON {"endpoint":"...","accessKey":"...",
    -- "secretKey":"...","useSSL":false}, or "" if not configured (then no
    -- Agent versions dropdown is shown on the dashboard for this env). See
    -- /admin/production's "MinIO (Agent versions)" field and
    -- discovery.ListAgentVersions. Existing DBs get this column from Open()
    -- (ensureColumn).
    minio_config TEXT NOT NULL DEFAULT '',
    first_seen TEXT NOT NULL,
    last_seen  TEXT NOT NULL,
    updated_at TEXT NOT NULL
);

-- Small key/value settings changed from the UI (e.g. auto stop/start on/off).
CREATE TABLE IF NOT EXISTS app_settings (
    key   TEXT PRIMARY KEY,
    value TEXT NOT NULL DEFAULT ''
);

-- One row per discovery run; result_json holds the proposed changes until an
-- admin applies or discards them.
CREATE TABLE IF NOT EXISTS discovery_runs (
    id          INTEGER PRIMARY KEY AUTOINCREMENT,
    started_by  TEXT NOT NULL,
    servers     TEXT NOT NULL,                     -- "staging,automation"
    status      TEXT NOT NULL DEFAULT 'running',   -- running|ready|applied|discarded|failed
    result_json TEXT NOT NULL DEFAULT '',
    error       TEXT NOT NULL DEFAULT '',
    started_at  TEXT NOT NULL,
    finished_at TEXT,
    decided_by  TEXT NOT NULL DEFAULT '',
    decided_at  TEXT
);
