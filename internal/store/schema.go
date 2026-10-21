package store

// schemaVersion is bumped whenever the tables below change shape. Open()
// refuses a database written by a different version rather than guessing at a
// migration, because a silently half-migrated history is worse than an error.
const schemaVersion = 2

// The schema is built around three identities, and keeping them apart is what
// makes historical comparison possible:
//
//	ticket        the label a human cares about -- which support case this was
//	collection_id a fingerprint of the collected data itself, so re-importing
//	              the same directory twice is idempotent, and so the same data
//	              filed under two ticket numbers is detectable
//	pack_id       a fingerprint of the rule and classifier packs that produced
//	              the numbers
//
// The pack fingerprint matters more than it looks. ASH's feature list is meant
// to grow, and extending it means re-scanning every stored ticket; pack_id is
// what tells you which stored runs are stale, and storing the packs themselves
// is what lets an old run still be interpreted after features/ has moved on.
const schemaSQL = `
CREATE TABLE ash_meta (
  key   TEXT PRIMARY KEY,
  value TEXT NOT NULL
) WITHOUT ROWID;

CREATE TABLE pack (
  pack_id TEXT NOT NULL,            -- fingerprint of the whole pack set
  kind    TEXT NOT NULL,            -- 'feature' | 'classifier' | 'action'
  name    TEXT NOT NULL,            -- file name of the pack
  body    TEXT NOT NULL,            -- the pack JSON, verbatim
  PRIMARY KEY (pack_id, kind, name)
) WITHOUT ROWID;

-- What a ticket turned out to be, kept per ticket rather than per run: the
-- resolution outlives any particular re-scan. This is the payload stage #3
-- exists to retrieve -- a matched historical ticket is only useful if you can
-- see how it was solved.
CREATE TABLE ticket (
  ticket     TEXT PRIMARY KEY,
  summary    TEXT,
  resolution TEXT,
  tags       TEXT,
  updated_at TEXT NOT NULL
) WITHOUT ROWID;

CREATE TABLE run (
  id            INTEGER PRIMARY KEY,
  ticket        TEXT    NOT NULL,
  dir           TEXT    NOT NULL,
  collection_id TEXT    NOT NULL,
  pack_id       TEXT    NOT NULL,
  hostname      TEXT,
  collected_at  TEXT,
  iterations    INTEGER,
  interval_s    REAL,
  trigger       TEXT,
  mysql_version TEXT,
  notes         TEXT,
  imported_at   TEXT    NOT NULL,
  n_features    INTEGER NOT NULL DEFAULT 0,
  n_missing     INTEGER NOT NULL DEFAULT 0,
  n_classifiers INTEGER NOT NULL DEFAULT 0,
  n_decided     INTEGER NOT NULL DEFAULT 0,
  UNIQUE (ticket, collection_id, pack_id)
);

CREATE TABLE feature (
  run_id   INTEGER NOT NULL REFERENCES run(id) ON DELETE CASCADE,
  name     TEXT    NOT NULL,
  instance TEXT    NOT NULL DEFAULT '',
  type     TEXT    NOT NULL,
  unit     TEXT,
  num      REAL,               -- numeric, and bool as 0/1
  str      TEXT,               -- string, and single-valued enum
  samples  INTEGER,            -- series length
  missing  INTEGER NOT NULL DEFAULT 0,
  note     TEXT,               -- why it is missing, or a caveat
  source   TEXT,               -- the file it came from
  PRIMARY KEY (run_id, name, instance)
) WITHOUT ROWID;

-- The reducers of every time-series, so a later stage can cluster on
-- A.avg / A.max / A.slope without re-reading the collection.
CREATE TABLE feature_stat (
  run_id   INTEGER NOT NULL REFERENCES run(id) ON DELETE CASCADE,
  name     TEXT    NOT NULL,
  instance TEXT    NOT NULL DEFAULT '',
  stat     TEXT    NOT NULL,
  value    REAL    NOT NULL,
  PRIMARY KEY (run_id, name, instance, stat)
) WITHOUT ROWID;

-- Members of set-valued enums: processlist states, plugins, error codes.
CREATE TABLE feature_member (
  run_id   INTEGER NOT NULL REFERENCES run(id) ON DELETE CASCADE,
  name     TEXT    NOT NULL,
  instance TEXT    NOT NULL DEFAULT '',
  member   TEXT    NOT NULL,
  PRIMARY KEY (run_id, name, instance, member)
) WITHOUT ROWID;

-- Raw samples. Written only with -series, because they are large and the
-- reducers above answer most questions.
CREATE TABLE feature_point (
  run_id   INTEGER NOT NULL REFERENCES run(id) ON DELETE CASCADE,
  name     TEXT    NOT NULL,
  instance TEXT    NOT NULL DEFAULT '',
  i        INTEGER NOT NULL,
  t        TEXT,
  v        REAL    NOT NULL,
  PRIMARY KEY (run_id, name, instance, i)
) WITHOUT ROWID;

CREATE TABLE classifier (
  run_id     INTEGER NOT NULL REFERENCES run(id) ON DELETE CASCADE,
  name       TEXT    NOT NULL,
  title      TEXT,
  pack       TEXT,
  label      TEXT,                 -- the human reading: "high, fluctuating"
  applicable INTEGER NOT NULL,
  unknown    INTEGER NOT NULL,
  reason     TEXT,
  confidence REAL,
  samples    INTEGER,
  PRIMARY KEY (run_id, name)
) WITHOUT ROWID;

CREATE TABLE classifier_group (
  run_id     INTEGER NOT NULL REFERENCES run(id) ON DELETE CASCADE,
  name       TEXT    NOT NULL,
  grp        TEXT    NOT NULL,
  value      REAL,
  unit       TEXT,
  top        TEXT,
  top_degree REAL,
  unknown    INTEGER NOT NULL DEFAULT 0,
  reason     TEXT,
  evidence   TEXT,                 -- newline-joined, human readable
  PRIMARY KEY (run_id, name, grp)
) WITHOUT ROWID;

-- The stage #3 input: one row per classifier.modifier, with its degree.
CREATE TABLE modifier (
  run_id   INTEGER NOT NULL REFERENCES run(id) ON DELETE CASCADE,
  name     TEXT    NOT NULL,
  grp      TEXT    NOT NULL,
  modifier TEXT    NOT NULL,
  degree   REAL    NOT NULL,
  PRIMARY KEY (run_id, name, modifier)
) WITHOUT ROWID;

-- Statistics the algorithms computed (Kendall tau, step score, correlations).
CREATE TABLE classifier_stat (
  run_id INTEGER NOT NULL REFERENCES run(id) ON DELETE CASCADE,
  name   TEXT    NOT NULL,
  grp    TEXT    NOT NULL,
  stat   TEXT    NOT NULL,
  value  REAL    NOT NULL,
  PRIMARY KEY (run_id, name, grp, stat)
) WITHOUT ROWID;

-- The obvious actions as they were evaluated when the run was stored: the
-- verdict and the text shown, so a stored ticket says what ASH told the
-- engineer at the time. Created on first write in databases that predate it;
-- see actionTableSQL.
` + actionTableSQL + `

-- What stage #5 said about a ticket: the brief it was given, the decision and
-- the reply, so a later engineer can see what ASH proposed and on what basis,
-- and so replies can be compared with the resolution once it is recorded.
` + replyTableSQL + `

CREATE INDEX run_ticket        ON run(ticket);
CREATE INDEX run_collection    ON run(collection_id);
CREATE INDEX feature_name      ON feature(name, instance);
CREATE INDEX feature_stat_name ON feature_stat(name, stat);
CREATE INDEX feature_member_m  ON feature_member(name, member);
CREATE INDEX modifier_key      ON modifier(name, modifier);
CREATE INDEX classifier_name   ON classifier(name);

-- The flat vector per run: what stage #3 clusters on. Zero degrees are left
-- out, and so is anything from a classifier that did not apply or could not be
-- decided -- a cluster must never be matched on evidence nobody collected.
CREATE VIEW vector AS
  SELECT r.id AS run_id, r.ticket, m.name || '.' || m.modifier AS key, m.degree
    FROM modifier m
    JOIN run r ON r.id = m.run_id
   WHERE m.degree > 0;

-- One row per ticket: the most recent run, which is usually the one to use
-- after the packs have been extended and everything re-scanned.
CREATE VIEW latest_run AS
  SELECT * FROM run WHERE id IN (SELECT MAX(id) FROM run GROUP BY ticket);

-- Readable verdicts.
CREATE VIEW verdict AS
  SELECT r.ticket, c.name, c.title, c.label, c.confidence
    FROM classifier c
    JOIN run r ON r.id = c.run_id
   WHERE c.applicable = 1 AND c.unknown = 0;

-- Which stored runs were produced by packs that are no longer current: the
-- answer to "what do I have to re-scan after extending the feature list".
-- A ticket with its latest run and whatever is known about its resolution.
CREATE VIEW ticket_summary AS
  SELECT r.ticket, r.id AS run_id, r.hostname, r.collected_at, r.mysql_version,
         r.n_decided, r.imported_at,
         COALESCE(t.summary, '')    AS summary,
         COALESCE(t.resolution, '') AS resolution,
         COALESCE(t.tags, '')       AS tags
    FROM latest_run r
    LEFT JOIN ticket t ON t.ticket = r.ticket;

CREATE VIEW run_pack AS
  SELECT r.id AS run_id, r.ticket, r.pack_id, r.imported_at,
         (SELECT COUNT(*) FROM pack p WHERE p.pack_id = r.pack_id) AS packs_stored
    FROM run r;
`

// actionTableSQL is the one table added since schema version 2. It is created
// with IF NOT EXISTS when a run is saved rather than by bumping the version,
// so a version-2 database keeps opening -- reading one never changes it, and
// its older runs simply have no actions recorded.
const actionTableSQL = `CREATE TABLE IF NOT EXISTS action (
  run_id        INTEGER NOT NULL REFERENCES run(id) ON DELETE CASCADE,
  name          TEXT    NOT NULL,
  title         TEXT,
  kind          TEXT,                -- 'violation' | 'remedy'
  severity      TEXT,
  degree        REAL,
  fired         INTEGER NOT NULL,    -- reported: over its threshold, not superseded
  unknown       INTEGER NOT NULL DEFAULT 0,
  reason        TEXT,
  superseded_by TEXT,
  do            TEXT,
  why           TEXT,
  cost          TEXT,
  evidence      TEXT,                -- JSON: [{"ref": ..., "value": ...}]
  pack          TEXT,
  labels        TEXT,                -- JSON: the action's labels
  source        TEXT,                -- where the advice is published
  PRIMARY KEY (run_id, name)
) WITHOUT ROWID;`

// replyTableSQL is created on first write, like actionTableSQL.
const replyTableSQL = `CREATE TABLE IF NOT EXISTS reply (
  id         INTEGER PRIMARY KEY,
  ticket     TEXT NOT NULL,
  created_at TEXT NOT NULL,
  decision   TEXT NOT NULL,
  provider   TEXT,
  model      TEXT,
  precedents TEXT,                 -- JSON: the selected tickets, in order
  run_ids    TEXT,                 -- JSON: the new ticket's runs it was drawn from
  brief      TEXT NOT NULL,        -- the prompt body, verbatim
  text       TEXT                  -- the reply; empty when declined
);`
