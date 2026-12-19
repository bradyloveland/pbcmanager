-- Restores started from the web UI. The client does the work and keeps its
-- own record; the server keeps this history, and the log once it's finished.
CREATE TABLE restores (
    id               TEXT PRIMARY KEY,
    client_id        TEXT NOT NULL,
    job_id           TEXT NOT NULL,
    job_name         TEXT NOT NULL,
    destination_id   TEXT NOT NULL,
    destination_name TEXT NOT NULL,
    snapshot         INTEGER NOT NULL,
    archive          TEXT NOT NULL,
    paths            TEXT NOT NULL,
    folder           TEXT NOT NULL,
    overwrite        INTEGER NOT NULL,
    target           TEXT NOT NULL,
    status           TEXT NOT NULL,
    summary          TEXT NOT NULL,
    restored         INTEGER NOT NULL DEFAULT 0,
    skipped          INTEGER NOT NULL DEFAULT 0,
    started          INTEGER NOT NULL,
    ended            INTEGER NOT NULL DEFAULT 0,
    log              TEXT NOT NULL DEFAULT ''
);
CREATE INDEX restores_job ON restores (job_id, id DESC);
