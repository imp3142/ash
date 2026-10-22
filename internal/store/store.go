// Package store persists extracted features and evaluated classifiers to
// SQLite, keyed by ticket, so that stage #3 has a history to cluster over.
//
// Without persistence each collection is analysed and forgotten, and
// clustering has nothing to work with: the whole point of ASH's stage #3 is
// that The Selected Tickets are compared against each other. This is the
// layer that makes "which ticket had what" answerable in SQL.
package store

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	_ "modernc.org/sqlite" // pure-Go driver: no cgo, no system library

	"ash/internal/action"
	"ash/internal/classify"
	"ash/internal/derive"
	"ash/internal/feature"
)

// Store is an open ASH database.
type Store struct {
	db   *sql.DB
	Path string
}

// Open opens or creates the database at path and verifies its schema version.
func Open(path string) (*Store, error) {
	if path == "" {
		return nil, errors.New("no database path")
	}
	// _time_format=sqlite keeps timestamps readable in the file itself;
	// busy_timeout makes concurrent imports wait rather than fail.
	dsn := path + "?_pragma=busy_timeout(10000)&_pragma=foreign_keys(1)&_pragma=journal_mode(WAL)"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	s := &Store{db: db, Path: path}
	if err := s.init(); err != nil {
		db.Close()
		return nil, err
	}
	return s, nil
}

func (s *Store) Close() error { return s.db.Close() }

// DB exposes the handle for the query escape hatch.
func (s *Store) DB() *sql.DB { return s.db }

func (s *Store) init() error {
	var n int
	err := s.db.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name='ash_meta'`).Scan(&n)
	if err != nil {
		return err
	}
	if n == 0 {
		if _, err := s.db.Exec(schemaSQL); err != nil {
			return fmt.Errorf("creating schema: %w", err)
		}
		_, err := s.db.Exec(`INSERT INTO ash_meta(key, value) VALUES('schema_version', ?), ('created_at', ?)`,
			fmt.Sprint(schemaVersion), now())
		return err
	}
	var got string
	if err := s.db.QueryRow(`SELECT value FROM ash_meta WHERE key='schema_version'`).Scan(&got); err != nil {
		return fmt.Errorf("reading schema version: %w", err)
	}
	if got != fmt.Sprint(schemaVersion) {
		return fmt.Errorf("%s was written by ASH schema version %s, this build expects %d; "+
			"use a different -db file", s.Path, got, schemaVersion)
	}
	return nil
}

func now() string { return time.Now().UTC().Format(time.RFC3339) }

// RunInfo identifies one analysis of one collection.
type RunInfo struct {
	Ticket       string
	Dir          string
	CollectionID string
	PackID       string
	Hostname     string
	CollectedAt  string
	Iterations   int
	IntervalS    float64
	Trigger      string
	MySQLVersion string
	Notes        string
}

// SaveOptions controls how much of a run is written.
type SaveOptions struct {
	// Series writes every raw sample. Off by default: the reducers in
	// feature_stat answer most questions at a fraction of the size.
	Series bool
	// Stats lists the reducers persisted for each time-series.
	Stats []string
	// Replace overwrites an existing run with the same identity triple
	// instead of leaving it alone.
	Replace bool
}

// DefaultStats are the reducers stored for every time-series feature. They are
// the ones a clustering or matching step is most likely to want, and any other
// can still be recomputed from feature_point when -series was used.
var DefaultStats = []string{"avg", "min", "max", "last", "p95", "stddev", "slope", "delta", "range", "count"}

// Result reports what a save did.
type Result struct {
	RunID    int64
	Replaced bool
	Skipped  bool // an identical run was already stored
	Features int
	Missing  int
	Points   int
	Classes  int
	Decided  int
	Actions  int // obvious actions that fired
}

// FindExisting returns the run already stored under this identity triple, if
// any. Checking first lets a caller skip extracting a capture that would only
// be skipped on save.
func (s *Store) FindExisting(ticket, collectionID, packID string) (int64, bool, error) {
	var id int64
	err := s.db.QueryRow(`SELECT id FROM run WHERE ticket=? AND collection_id=? AND pack_id=?`,
		ticket, collectionID, packID).Scan(&id)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return 0, false, nil
	case err != nil:
		return 0, false, err
	}
	return id, true, nil
}

// SaveRun writes one analysis. The identity triple (ticket, collection, packs)
// makes it idempotent: importing the same directory twice with the same rules
// is a no-op unless Replace is set. actions are the obvious actions evaluated
// against the same collection, fired or not.
func (s *Store) SaveRun(info RunInfo, res *derive.Resolver, feats []*feature.Value,
	results []*classify.Result, actions []*action.Result, packs []Pack, opts SaveOptions) (*Result, error) {

	out := &Result{}
	if len(opts.Stats) == 0 {
		opts.Stats = DefaultStats
	}

	var existing int64
	err := s.db.QueryRow(`SELECT id FROM run WHERE ticket=? AND collection_id=? AND pack_id=?`,
		info.Ticket, info.CollectionID, info.PackID).Scan(&existing)
	switch {
	case err == nil && !opts.Replace:
		out.RunID, out.Skipped = existing, true
		return out, nil
	case err != nil && !errors.Is(err, sql.ErrNoRows):
		return nil, err
	}

	tx, err := s.db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()

	if existing != 0 {
		if _, err := tx.Exec(`DELETE FROM run WHERE id=?`, existing); err != nil {
			return nil, err
		}
		out.Replaced = true
	}

	for _, v := range feats {
		if v.Missing {
			out.Missing++
		}
	}
	for _, r := range results {
		if r.Applicable && !r.Unknown {
			out.Decided++
		}
	}
	out.Features, out.Classes = len(feats), len(results)

	r, err := tx.Exec(`INSERT INTO run
		(ticket, dir, collection_id, pack_id, hostname, collected_at, iterations,
		 interval_s, trigger, mysql_version, notes, imported_at,
		 n_features, n_missing, n_classifiers, n_decided)
		VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		info.Ticket, info.Dir, info.CollectionID, info.PackID, nullStr(info.Hostname),
		nullStr(info.CollectedAt), info.Iterations, info.IntervalS, nullStr(info.Trigger),
		nullStr(info.MySQLVersion), nullStr(info.Notes), now(),
		out.Features, out.Missing, out.Classes, out.Decided)
	if err != nil {
		return nil, fmt.Errorf("inserting run: %w", err)
	}
	runID, err := r.LastInsertId()
	if err != nil {
		return nil, err
	}
	out.RunID = runID

	if err := savePacks(tx, info.PackID, packs); err != nil {
		return nil, err
	}
	points, err := saveFeatures(tx, runID, res, feats, opts)
	if err != nil {
		return nil, err
	}
	out.Points = points
	if err := saveClassifiers(tx, runID, results); err != nil {
		return nil, err
	}
	if err := saveActions(tx, runID, actions); err != nil {
		return nil, err
	}
	for _, a := range actions {
		if a.Fired {
			out.Actions++
		}
	}
	return out, tx.Commit()
}

// actionColumnsAdded are the action table's columns newer than the table
// itself. A table created before them gets them on the next write.
var actionColumnsAdded = []string{"labels", "source"}

func columnsOf(q interface {
	Query(string, ...any) (*sql.Rows, error)
}, table string) (map[string]bool, error) {
	rows, err := q.Query(`SELECT name FROM pragma_table_info(?)`, table)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	cols := map[string]bool{}
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err != nil {
			return nil, err
		}
		cols[n] = true
	}
	return cols, rows.Err()
}

func saveActions(tx *sql.Tx, runID int64, actions []*action.Result) error {
	if _, err := tx.Exec(actionTableSQL); err != nil {
		return fmt.Errorf("creating the action table: %w", err)
	}
	cols, err := columnsOf(tx, "action")
	if err != nil {
		return err
	}
	for _, c := range actionColumnsAdded {
		if !cols[c] {
			if _, err := tx.Exec(`ALTER TABLE action ADD COLUMN ` + c + ` TEXT`); err != nil {
				return fmt.Errorf("adding action.%s: %w", c, err)
			}
		}
	}
	st, err := tx.Prepare(`INSERT INTO action
		(run_id, name, title, kind, severity, degree, fired, unknown, reason, superseded_by,
		 do, why, cost, evidence, pack, labels, source)
		VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`)
	if err != nil {
		return err
	}
	defer st.Close()
	for _, a := range actions {
		var evidence any
		if len(a.Evidence) > 0 {
			b, err := json.Marshal(a.Evidence)
			if err != nil {
				return err
			}
			evidence = string(b)
		}
		var labels any
		if len(a.Labels) > 0 {
			b, err := json.Marshal(a.Labels)
			if err != nil {
				return err
			}
			labels = string(b)
		}
		if _, err := st.Exec(runID, a.Name, nullStr(a.Title), nullStr(a.Kind), nullStr(a.Severity),
			jsonSafe(a.Degree), boolInt(a.Fired), boolInt(a.Unknown), nullStr(a.Reason),
			nullStr(a.SupersededBy), nullStr(a.Do), nullStr(a.Why), nullStr(a.Cost), evidence,
			nullStr(a.Pack), labels, nullStr(a.Source)); err != nil {
			return fmt.Errorf("storing action %s: %w", a.Name, err)
		}
	}
	return nil
}

// Actions reads back the obvious actions stored with a run, in the order they
// were reported: fired first, most severe first. recorded is false when the
// run predates the action table, which is different from a run on which no
// action fired.
func (s *Store) Actions(runID int64) (out []*action.Result, recorded bool, err error) {
	var n int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name='action'`).Scan(&n); err != nil {
		return nil, false, err
	}
	if n == 0 {
		return nil, false, nil
	}
	// Columns added after the table first shipped read as empty where an
	// older table lacks them; reading never alters a database.
	cols, err := columnsOf(s.db, "action")
	if err != nil {
		return nil, false, err
	}
	newer := map[string]string{}
	for _, c := range actionColumnsAdded {
		newer[c] = "''"
		if cols[c] {
			newer[c] = "COALESCE(" + c + ",'')"
		}
	}
	rows, err := s.db.Query(`SELECT name, COALESCE(title,''), COALESCE(kind,''), COALESCE(severity,''),
		COALESCE(degree,0), fired, unknown, COALESCE(reason,''), COALESCE(superseded_by,''),
		COALESCE(do,''), COALESCE(why,''), COALESCE(cost,''), COALESCE(evidence,''), COALESCE(pack,''),
		`+newer["labels"]+`, `+newer["source"]+`
		FROM action WHERE run_id=?`, runID)
	if err != nil {
		return nil, false, err
	}
	defer rows.Close()
	for rows.Next() {
		a := &action.Result{}
		var fired, unknown int
		var evidence, labels string
		if err := rows.Scan(&a.Name, &a.Title, &a.Kind, &a.Severity, &a.Degree, &fired, &unknown,
			&a.Reason, &a.SupersededBy, &a.Do, &a.Why, &a.Cost, &evidence, &a.Pack, &labels, &a.Source); err != nil {
			return nil, false, err
		}
		if labels != "" {
			if err := json.Unmarshal([]byte(labels), &a.Labels); err != nil {
				return nil, false, fmt.Errorf("action %s: labels: %w", a.Name, err)
			}
		}
		a.Fired, a.Unknown = fired != 0, unknown != 0
		if evidence != "" {
			if err := json.Unmarshal([]byte(evidence), &a.Evidence); err != nil {
				return nil, false, fmt.Errorf("action %s: evidence: %w", a.Name, err)
			}
		}
		out = append(out, a)
		recorded = true
	}
	if err := rows.Err(); err != nil {
		return nil, false, err
	}
	action.Sort(out)
	return out, recorded, nil
}

// Pack is one rule or classifier pack, stored so that a historical run stays
// interpretable after the packs on disk have changed.
type Pack struct {
	Kind string // "feature" or "classifier"
	Name string
	Body []byte
}

func savePacks(tx *sql.Tx, packID string, packs []Pack) error {
	st, err := tx.Prepare(`INSERT OR IGNORE INTO pack(pack_id, kind, name, body) VALUES (?,?,?,?)`)
	if err != nil {
		return err
	}
	defer st.Close()
	for _, p := range packs {
		if _, err := st.Exec(packID, p.Kind, p.Name, string(p.Body)); err != nil {
			return fmt.Errorf("storing pack %s/%s: %w", p.Kind, p.Name, err)
		}
	}
	return nil
}

func saveFeatures(tx *sql.Tx, runID int64, res *derive.Resolver, feats []*feature.Value, opts SaveOptions) (int, error) {
	insFeat, err := tx.Prepare(`INSERT INTO feature
		(run_id, name, instance, type, unit, num, str, samples, missing, note, source)
		VALUES (?,?,?,?,?,?,?,?,?,?,?)`)
	if err != nil {
		return 0, err
	}
	defer insFeat.Close()
	insStat, err := tx.Prepare(`INSERT OR REPLACE INTO feature_stat(run_id, name, instance, stat, value) VALUES (?,?,?,?,?)`)
	if err != nil {
		return 0, err
	}
	defer insStat.Close()
	insMember, err := tx.Prepare(`INSERT OR IGNORE INTO feature_member(run_id, name, instance, member) VALUES (?,?,?,?)`)
	if err != nil {
		return 0, err
	}
	defer insMember.Close()
	insPoint, err := tx.Prepare(`INSERT OR REPLACE INTO feature_point(run_id, name, instance, i, t, v) VALUES (?,?,?,?,?,?)`)
	if err != nil {
		return 0, err
	}
	defer insPoint.Close()

	points := 0
	for _, v := range feats {
		var num, str any
		var samples any
		if !v.Missing {
			switch v.Type {
			case feature.TypeNumeric:
				num = jsonSafe(v.Num)
			case feature.TypeBool:
				if v.Bool {
					num = 1.0
				} else {
					num = 0.0
				}
			case feature.TypeString:
				str = v.Str
			case feature.TypeEnum:
				if v.Enum != nil && v.Enum.Multi {
					str = strings.Join(v.Set, ",")
				} else {
					str = v.Str
				}
			case feature.TypeSeries:
				samples = len(v.Points)
			}
		}
		if _, err := insFeat.Exec(runID, v.Name, v.Instance, string(v.Type), nullStr(v.Unit),
			num, str, samples, boolInt(v.Missing), nullStr(v.Note), nullStr(v.Source)); err != nil {
			return points, fmt.Errorf("storing feature %s: %w", v.Key(), err)
		}
		if v.Missing {
			continue
		}
		if v.Type == feature.TypeEnum && v.Enum != nil && v.Enum.Multi {
			for _, m := range v.Set {
				if _, err := insMember.Exec(runID, v.Name, v.Instance, m); err != nil {
					return points, err
				}
			}
		}
		if v.Type != feature.TypeSeries {
			continue
		}
		for _, acc := range opts.Stats {
			f, err := derive.Apply(v.Points, acc, res.Interval)
			if err != nil || math.IsNaN(f) || math.IsInf(f, 0) {
				continue
			}
			if _, err := insStat.Exec(runID, v.Name, v.Instance, acc, f); err != nil {
				return points, err
			}
		}
		if !opts.Series {
			continue
		}
		for _, p := range v.Points {
			var ts any
			if !p.T.IsZero() {
				ts = p.T.Format(time.RFC3339)
			}
			if _, err := insPoint.Exec(runID, v.Name, v.Instance, p.I, ts, jsonSafe(p.V)); err != nil {
				return points, err
			}
			points++
		}
	}
	return points, nil
}

func saveClassifiers(tx *sql.Tx, runID int64, results []*classify.Result) error {
	insCls, err := tx.Prepare(`INSERT INTO classifier
		(run_id, name, title, pack, label, applicable, unknown, reason, confidence, samples)
		VALUES (?,?,?,?,?,?,?,?,?,?)`)
	if err != nil {
		return err
	}
	defer insCls.Close()
	insGrp, err := tx.Prepare(`INSERT INTO classifier_group
		(run_id, name, grp, value, unit, top, top_degree, unknown, reason, evidence)
		VALUES (?,?,?,?,?,?,?,?,?,?)`)
	if err != nil {
		return err
	}
	defer insGrp.Close()
	insMod, err := tx.Prepare(`INSERT OR REPLACE INTO modifier(run_id, name, grp, modifier, degree) VALUES (?,?,?,?,?)`)
	if err != nil {
		return err
	}
	defer insMod.Close()
	insStat, err := tx.Prepare(`INSERT OR REPLACE INTO classifier_stat(run_id, name, grp, stat, value) VALUES (?,?,?,?,?)`)
	if err != nil {
		return err
	}
	defer insStat.Close()

	for _, r := range results {
		if _, err := insCls.Exec(runID, r.Name, nullStr(r.Title), nullStr(r.Pack), nullStr(r.Label()),
			boolInt(r.Applicable), boolInt(r.Unknown), nullStr(r.Reason), r.Confidence, r.Samples); err != nil {
			return fmt.Errorf("storing classifier %s: %w", r.Name, err)
		}
		for _, g := range r.Groups {
			var val any
			if g.Value != nil && !math.IsNaN(*g.Value) && !math.IsInf(*g.Value, 0) {
				val = *g.Value
			}
			if _, err := insGrp.Exec(runID, r.Name, g.Name, val, nullStr(g.Unit), nullStr(g.Top),
				g.TopDegree, boolInt(g.Unknown), nullStr(g.Reason),
				nullStr(strings.Join(g.Evidence, "\n"))); err != nil {
				return err
			}
			// Modifiers of an inapplicable or undecidable classifier are not
			// stored: a later stage must not be able to match on them.
			if !r.Applicable || r.Unknown || g.Unknown {
				continue
			}
			for _, m := range g.Modifiers {
				if _, err := insMod.Exec(runID, r.Name, g.Name, m.Name, m.Degree); err != nil {
					return err
				}
			}
			for k, v := range g.Statistics {
				if math.IsNaN(v) || math.IsInf(v, 0) {
					continue
				}
				if _, err := insStat.Exec(runID, r.Name, g.Name, k, v); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

func nullStr(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

func jsonSafe(f float64) any {
	if math.IsNaN(f) || math.IsInf(f, 0) {
		return nil
	}
	return f
}

// ---------------------------------------------------------------------------
// reading back
// ---------------------------------------------------------------------------

// Run is a stored run's metadata.
type Run struct {
	ID           int64
	Ticket       string
	Dir          string
	CollectionID string
	PackID       string
	Hostname     string
	CollectedAt  string
	MySQLVersion string
	ImportedAt   string
	Features     int
	Missing      int
	Classifiers  int
	Decided      int
	Notes        string
	Trigger      string
	Iterations   int
	IntervalS    float64
}

// Runs lists stored runs, newest first. ticket filters by an exact ticket.
func (s *Store) Runs(ticket string) ([]Run, error) {
	q := `SELECT id, ticket, dir, collection_id, pack_id,
	             COALESCE(hostname,''), COALESCE(collected_at,''), COALESCE(mysql_version,''),
	             imported_at, n_features, n_missing, n_classifiers, n_decided, COALESCE(notes,''),
	             COALESCE(trigger,''), COALESCE(iterations,0), COALESCE(interval_s,0)
	        FROM run`
	var args []any
	if ticket != "" {
		q += ` WHERE ticket = ?`
		args = append(args, ticket)
	}
	q += ` ORDER BY id DESC`
	rows, err := s.db.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Run
	for rows.Next() {
		var r Run
		if err := rows.Scan(&r.ID, &r.Ticket, &r.Dir, &r.CollectionID, &r.PackID, &r.Hostname,
			&r.CollectedAt, &r.MySQLVersion, &r.ImportedAt, &r.Features, &r.Missing,
			&r.Classifiers, &r.Decided, &r.Notes, &r.Trigger, &r.Iterations, &r.IntervalS); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// Vector reads back the stage #3 input for one run.
func (s *Store) Vector(runID int64) (map[string]float64, error) {
	rows, err := s.db.Query(`SELECT key, degree FROM vector WHERE run_id = ? ORDER BY key`, runID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]float64{}
	for rows.Next() {
		var k string
		var d float64
		if err := rows.Scan(&k, &d); err != nil {
			return nil, err
		}
		out[k] = d
	}
	return out, rows.Err()
}

// Query runs arbitrary SQL and returns the rows as strings, which is enough
// for a command-line escape hatch over a schema this small.
func (s *Store) Query(q string, args ...any) ([]string, [][]string, error) {
	rows, err := s.db.Query(q, args...)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	cols, err := rows.Columns()
	if err != nil {
		return nil, nil, err
	}
	var out [][]string
	for rows.Next() {
		cells := make([]any, len(cols))
		for i := range cells {
			cells[i] = new(any)
		}
		if err := rows.Scan(cells...); err != nil {
			return nil, nil, err
		}
		rec := make([]string, len(cols))
		for i, c := range cells {
			rec[i] = render(*(c.(*any)))
		}
		out = append(out, rec)
	}
	return cols, out, rows.Err()
}

func render(v any) string {
	switch x := v.(type) {
	case nil:
		return ""
	case []byte:
		return string(x)
	case float64:
		return strings.TrimRight(strings.TrimRight(fmt.Sprintf("%.6f", x), "0"), ".")
	default:
		return fmt.Sprint(x)
	}
}

// Exec runs a statement that returns no rows.
func (s *Store) Exec(q string, args ...any) (int64, error) {
	r, err := s.db.Exec(q, args...)
	if err != nil {
		return 0, err
	}
	n, _ := r.RowsAffected()
	return n, nil
}

// ---------------------------------------------------------------------------
// fingerprints
// ---------------------------------------------------------------------------

// CollectionID fingerprints a collection directory: every file's relative path
// and size, plus the full contents of the small files that identify the
// capture. Sizes alone would be a weak identity, and hashing gigabytes of
// pmp dumps to re-check an import would not be worth it.
// CaptureID identifies one capture: a pt-stalk directory, or one MySQL
// service of a pmm-dump, which shares its directory with the dump's other
// services.
func CaptureID(dir, service string) (string, error) {
	id, err := CollectionID(dir)
	if err != nil || service == "" {
		return id, err
	}
	h := sha256.Sum256([]byte(id + "\x00" + service))
	return "sha256:" + hex.EncodeToString(h[:])[:32], nil
}

func CollectionID(dir string) (string, error) {
	h := sha256.New()
	// An attached error log is one file: its identity is its content.
	if st, err := os.Stat(dir); err == nil && st.Mode().IsRegular() {
		f, err := os.Open(dir)
		if err != nil {
			return "", err
		}
		defer f.Close()
		if _, err := io.Copy(h, f); err != nil {
			return "", err
		}
		return "sha256:" + hex.EncodeToString(h.Sum(nil))[:32], nil
	}
	var names []string
	sizes := map[string]int64{}
	err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		rel, rerr := filepath.Rel(dir, path)
		if rerr != nil {
			return nil
		}
		info, ierr := d.Info()
		if ierr != nil {
			return nil
		}
		names = append(names, rel)
		sizes[rel] = info.Size()
		return nil
	})
	if err != nil {
		return "", err
	}
	sort.Strings(names)
	for _, n := range names {
		fmt.Fprintf(h, "%s\x00%d\n", n, sizes[n])
	}
	// The identifying files, in full: the pt-stalk invocation, the host name
	// and the collector's own log.
	for _, n := range names {
		base := filepath.Base(n)
		if !strings.HasSuffix(base, "-trigger") && !strings.HasSuffix(base, "-hostname") &&
			!strings.HasSuffix(base, "-output") {
			continue
		}
		b, rerr := os.ReadFile(filepath.Join(dir, n))
		if rerr != nil {
			continue
		}
		h.Write([]byte(n))
		h.Write(b)
	}
	return "sha256:" + hex.EncodeToString(h.Sum(nil))[:32], nil
}

// PackID fingerprints the rule and classifier packs that produced a run. When
// the packs change this changes, which is how a stored run is known to be
// stale and in need of a re-scan.
func PackID(packs []Pack) string {
	sorted := append([]Pack(nil), packs...)
	sort.Slice(sorted, func(i, j int) bool {
		if sorted[i].Kind != sorted[j].Kind {
			return sorted[i].Kind < sorted[j].Kind
		}
		return sorted[i].Name < sorted[j].Name
	})
	h := sha256.New()
	for _, p := range sorted {
		fmt.Fprintf(h, "%s\x00%s\x00%d\n", p.Kind, p.Name, len(p.Body))
		h.Write(p.Body)
	}
	return "sha256:" + hex.EncodeToString(h.Sum(nil))[:32]
}

// ---------------------------------------------------------------------------
// stage #3 support: whole vectors, and what a ticket turned out to be
// ---------------------------------------------------------------------------

// RunVector is one stored run's classifier vector, as stage #3 needs it.
//
// Degrees carries every modifier of every *decided* classifier, zeros
// included. The zeros matter: a modifier that was evaluated and came out zero
// is evidence, while one that is absent from the map was never established,
// and similarity must not treat the two alike.
type RunVector struct {
	RunID    int64
	Ticket   string
	Hostname string
	// Dir and CollectionID say which capture the run analysed. A ticket can
	// carry several -- one per node, or before and during an incident -- and
	// each is a run of its own.
	Dir          string
	CollectionID string
	// Kind is the attachment's kind (pt-stalk, pmm-dump, error-log), and
	// SpanFrom/SpanTo the stretch of time it observed; runs stored before
	// attachments were recorded read as pt-stalk with no span.
	Kind             string
	SpanFrom, SpanTo time.Time
	SpanZoned        bool
	Degrees          map[string]float64
	Confidence       map[string]float64 // per classifier name
	Summary          string
	Resolution       string
}

// Vectors loads the full vector of every stored run, newest first. With
// `latest` only the most recent run per ticket is returned, which is what a
// comparison wants after the packs have been extended and everything
// re-scanned.
//
// With latest set, each capture contributes its newest run: a ticket stored
// with three captures yields three vectors, and a capture re-stored after the
// packs changed yields only the re-stored one.
func (s *Store) Vectors(latest bool) ([]*RunVector, error) {
	return s.vectors(latest, "")
}

// TicketVectors is Vectors for one ticket: the newest run of each of its
// captures.
func (s *Store) TicketVectors(ticket string) ([]*RunVector, error) {
	return s.vectors(true, ticket)
}

func (s *Store) vectors(latest bool, ticket string) ([]*RunVector, error) {
	var where []string
	var args []any
	if latest {
		where = append(where, `r.id IN (SELECT MAX(id) FROM run GROUP BY ticket, collection_id)`)
	}
	if ticket != "" {
		where = append(where, `r.ticket = ?`)
		args = append(args, ticket)
	}
	q := `SELECT r.id, r.ticket, COALESCE(r.hostname,''), r.dir, r.collection_id,
	             COALESCE(t.summary,''), COALESCE(t.resolution,'')
	        FROM run r
	        LEFT JOIN ticket t ON t.ticket = r.ticket`
	if len(where) > 0 {
		q += " WHERE " + strings.Join(where, " AND ")
	}
	rows, err := s.db.Query(q+` ORDER BY r.id DESC`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*RunVector
	byID := map[int64]*RunVector{}
	for rows.Next() {
		v := &RunVector{Degrees: map[string]float64{}, Confidence: map[string]float64{}}
		if err := rows.Scan(&v.RunID, &v.Ticket, &v.Hostname, &v.Dir, &v.CollectionID,
			&v.Summary, &v.Resolution); err != nil {
			return nil, err
		}
		out = append(out, v)
		byID[v.RunID] = v
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(out) == 0 {
		return out, nil
	}

	if err := s.loadAttachments(byID); err != nil {
		return nil, err
	}

	// One pass over the modifier table rather than a query per run.
	mrows, err := s.db.Query(`SELECT run_id, name, modifier, degree FROM modifier`)
	if err != nil {
		return nil, err
	}
	defer mrows.Close()
	for mrows.Next() {
		var id int64
		var name, mod string
		var deg float64
		if err := mrows.Scan(&id, &name, &mod, &deg); err != nil {
			return nil, err
		}
		if v, ok := byID[id]; ok {
			v.Degrees[name+"."+mod] = deg
		}
	}
	if err := mrows.Err(); err != nil {
		return nil, err
	}

	crows, err := s.db.Query(`SELECT run_id, name, COALESCE(confidence, 1) FROM classifier
	                           WHERE applicable = 1 AND unknown = 0`)
	if err != nil {
		return nil, err
	}
	defer crows.Close()
	for crows.Next() {
		var id int64
		var name string
		var conf float64
		if err := crows.Scan(&id, &name, &conf); err != nil {
			return nil, err
		}
		if v, ok := byID[id]; ok {
			v.Confidence[name] = conf
		}
	}
	return out, crows.Err()
}

// TicketNote is what is known about a ticket's outcome.
type TicketNote struct {
	Ticket     string
	Summary    string
	Resolution string
	Tags       string
	UpdatedAt  string
}

// Annotate records or updates what a ticket turned out to be. Empty fields
// leave the stored value alone, so a summary can be added without retyping a
// resolution.
func (s *Store) Annotate(n TicketNote) error {
	if n.Ticket == "" {
		return errors.New("no ticket")
	}
	_, err := s.db.Exec(`
		INSERT INTO ticket(ticket, summary, resolution, tags, updated_at)
		VALUES (?,?,?,?,?)
		ON CONFLICT(ticket) DO UPDATE SET
		  summary    = COALESCE(NULLIF(excluded.summary, ''),    ticket.summary),
		  resolution = COALESCE(NULLIF(excluded.resolution, ''), ticket.resolution),
		  tags       = COALESCE(NULLIF(excluded.tags, ''),       ticket.tags),
		  updated_at = excluded.updated_at`,
		n.Ticket, n.Summary, n.Resolution, n.Tags, now())
	return err
}

// Note reads a ticket's annotation.
func (s *Store) Note(ticket string) (TicketNote, error) {
	var n TicketNote
	err := s.db.QueryRow(`SELECT ticket, COALESCE(summary,''), COALESCE(resolution,''),
	                             COALESCE(tags,''), updated_at
	                        FROM ticket WHERE ticket = ?`, ticket).
		Scan(&n.Ticket, &n.Summary, &n.Resolution, &n.Tags, &n.UpdatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return TicketNote{Ticket: ticket}, nil
	}
	return n, err
}

// ---------------------------------------------------------------------------
// reading a stored run back in full
// ---------------------------------------------------------------------------

// StoredModifier is one classifier modifier and its degree.
type StoredModifier struct {
	Group  string  `json:"group"`
	Name   string  `json:"name"`
	Degree float64 `json:"degree"`
}

// StoredGroup is one axis of a stored classifier.
type StoredGroup struct {
	Name       string             `json:"name"`
	Value      *float64           `json:"value,omitempty"`
	Unit       string             `json:"unit,omitempty"`
	Top        string             `json:"top,omitempty"`
	TopDegree  float64            `json:"top_degree,omitempty"`
	Unknown    bool               `json:"unknown,omitempty"`
	Reason     string             `json:"reason,omitempty"`
	Evidence   []string           `json:"evidence,omitempty"`
	Statistics map[string]float64 `json:"statistics,omitempty"`
	Modifiers  []StoredModifier   `json:"modifiers,omitempty"`
}

// StoredClassifier is one classifier as it was recorded.
type StoredClassifier struct {
	Name       string        `json:"name"`
	Title      string        `json:"title,omitempty"`
	Pack       string        `json:"pack,omitempty"`
	Label      string        `json:"label,omitempty"`
	Applicable bool          `json:"applicable"`
	Unknown    bool          `json:"unknown,omitempty"`
	Reason     string        `json:"reason,omitempty"`
	Confidence float64       `json:"confidence"`
	Samples    int           `json:"samples,omitempty"`
	Groups     []StoredGroup `json:"groups,omitempty"`
}

// Classifiers reads back every classifier recorded for a run, in name order.
// The verdicts are returned as they were computed at import time, not
// re-derived: that is the point of storing them.
func (s *Store) Classifiers(runID int64) ([]*StoredClassifier, error) {
	rows, err := s.db.Query(`SELECT name, COALESCE(title,''), COALESCE(pack,''), COALESCE(label,''),
	                                applicable, unknown, COALESCE(reason,''),
	                                COALESCE(confidence,0), COALESCE(samples,0)
	                           FROM classifier WHERE run_id = ? ORDER BY name`, runID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*StoredClassifier
	byName := map[string]*StoredClassifier{}
	for rows.Next() {
		c := &StoredClassifier{}
		var app, unk int
		if err := rows.Scan(&c.Name, &c.Title, &c.Pack, &c.Label, &app, &unk,
			&c.Reason, &c.Confidence, &c.Samples); err != nil {
			return nil, err
		}
		c.Applicable, c.Unknown = app != 0, unk != 0
		out = append(out, c)
		byName[c.Name] = c
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(out) == 0 {
		return out, nil
	}

	// Groups are read first and assembled afterwards. Taking a pointer into
	// c.Groups while still appending to it would alias a slice that
	// reallocates, and every group but the last would silently lose its
	// modifiers.
	grows, err := s.db.Query(`SELECT name, grp, value, COALESCE(unit,''), COALESCE(top,''),
	                                 COALESCE(top_degree,0), unknown, COALESCE(reason,''),
	                                 COALESCE(evidence,'')
	                            FROM classifier_group WHERE run_id = ? ORDER BY name, grp`, runID)
	if err != nil {
		return nil, err
	}
	defer grows.Close()
	for grows.Next() {
		var name, grp, unit, top, reason, evidence string
		var value *float64
		var unk int
		var topDeg float64
		if err := grows.Scan(&name, &grp, &value, &unit, &top, &topDeg, &unk, &reason, &evidence); err != nil {
			return nil, err
		}
		c, ok := byName[name]
		if !ok {
			continue
		}
		g := StoredGroup{Name: grp, Value: value, Unit: unit, Top: top,
			TopDegree: topDeg, Unknown: unk != 0, Reason: reason}
		if evidence != "" {
			g.Evidence = strings.Split(evidence, "\n")
		}
		c.Groups = append(c.Groups, g)
	}
	if err := grows.Err(); err != nil {
		return nil, err
	}

	// Where each (classifier, group) pair ended up, now that no more
	// appending will happen.
	type slot struct {
		c *StoredClassifier
		i int
	}
	slots := map[string]slot{}
	for _, c := range out {
		for i := range c.Groups {
			slots[c.Name+"\x00"+c.Groups[i].Name] = slot{c, i}
		}
	}

	mrows, err := s.db.Query(`SELECT name, grp, modifier, degree FROM modifier
	                           WHERE run_id = ? ORDER BY name, grp, modifier`, runID)
	if err != nil {
		return nil, err
	}
	defer mrows.Close()
	for mrows.Next() {
		var name, grp, mod string
		var deg float64
		if err := mrows.Scan(&name, &grp, &mod, &deg); err != nil {
			return nil, err
		}
		if sl, ok := slots[name+"\x00"+grp]; ok {
			g := &sl.c.Groups[sl.i]
			g.Modifiers = append(g.Modifiers, StoredModifier{Group: grp, Name: mod, Degree: deg})
		}
	}
	if err := mrows.Err(); err != nil {
		return nil, err
	}

	srows, err := s.db.Query(`SELECT name, grp, stat, value FROM classifier_stat WHERE run_id = ?`, runID)
	if err != nil {
		return nil, err
	}
	defer srows.Close()
	for srows.Next() {
		var name, grp, stat string
		var v float64
		if err := srows.Scan(&name, &grp, &stat, &v); err != nil {
			return nil, err
		}
		if sl, ok := slots[name+"\x00"+grp]; ok {
			g := &sl.c.Groups[sl.i]
			if g.Statistics == nil {
				g.Statistics = map[string]float64{}
			}
			g.Statistics[stat] = v
		}
	}
	return out, srows.Err()
}

// StoredFeature is one feature as it was recorded.
type StoredFeature struct {
	Name     string             `json:"name"`
	Instance string             `json:"instance,omitempty"`
	Type     string             `json:"type"`
	Unit     string             `json:"unit,omitempty"`
	Num      *float64           `json:"num,omitempty"`
	Str      string             `json:"str,omitempty"`
	Samples  int                `json:"samples,omitempty"`
	Missing  bool               `json:"missing,omitempty"`
	Note     string             `json:"note,omitempty"`
	Source   string             `json:"source,omitempty"`
	Stats    map[string]float64 `json:"stats,omitempty"`
	Members  []string           `json:"members,omitempty"`
}

// Features reads back a run's features. A glob filters by name; an empty glob
// returns everything, which is usually more than anyone wants to read.
func (s *Store) Features(runID int64, glob string) ([]*StoredFeature, error) {
	rows, err := s.db.Query(`SELECT name, instance, type, COALESCE(unit,''), num,
	                                COALESCE(str,''), COALESCE(samples,0), missing,
	                                COALESCE(note,''), COALESCE(source,'')
	                           FROM feature WHERE run_id = ? ORDER BY name, instance`, runID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*StoredFeature
	byKey := map[string]*StoredFeature{}
	for rows.Next() {
		f := &StoredFeature{}
		var miss int
		if err := rows.Scan(&f.Name, &f.Instance, &f.Type, &f.Unit, &f.Num,
			&f.Str, &f.Samples, &miss, &f.Note, &f.Source); err != nil {
			return nil, err
		}
		f.Missing = miss != 0
		if glob != "" && !globMatch(glob, f.Name) {
			continue
		}
		out = append(out, f)
		byKey[f.Name+"\x00"+f.Instance] = f // f is a pointer to its own struct, not into a slice
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(out) == 0 {
		return out, nil
	}

	srows, err := s.db.Query(`SELECT name, instance, stat, value FROM feature_stat WHERE run_id = ?`, runID)
	if err != nil {
		return nil, err
	}
	defer srows.Close()
	for srows.Next() {
		var name, inst, stat string
		var v float64
		if err := srows.Scan(&name, &inst, &stat, &v); err != nil {
			return nil, err
		}
		if f, ok := byKey[name+"\x00"+inst]; ok {
			if f.Stats == nil {
				f.Stats = map[string]float64{}
			}
			f.Stats[stat] = v
		}
	}
	if err := srows.Err(); err != nil {
		return nil, err
	}

	mrows, err := s.db.Query(`SELECT name, instance, member FROM feature_member
	                           WHERE run_id = ? ORDER BY member`, runID)
	if err != nil {
		return nil, err
	}
	defer mrows.Close()
	for mrows.Next() {
		var name, inst, member string
		if err := mrows.Scan(&name, &inst, &member); err != nil {
			return nil, err
		}
		if f, ok := byKey[name+"\x00"+inst]; ok {
			f.Members = append(f.Members, member)
		}
	}
	return out, mrows.Err()
}

func globMatch(pattern, name string) bool {
	ok, err := filepath.Match(pattern, name)
	return err == nil && ok
}

// FindRun resolves a ticket or an explicit run id to one stored run. With a
// ticket and no id it returns the newest run for that ticket.
func (s *Store) FindRun(ticket string, runID int64) (*Run, error) {
	if runID != 0 {
		runs, err := s.Runs("")
		if err != nil {
			return nil, err
		}
		for i := range runs {
			if runs[i].ID == runID {
				return &runs[i], nil
			}
		}
		return nil, fmt.Errorf("no run %d in %s", runID, s.Path)
	}
	runs, err := s.Runs(ticket)
	if err != nil {
		return nil, err
	}
	if len(runs) == 0 {
		known, kerr := s.Tickets()
		if kerr == nil && len(known) > 0 {
			return nil, fmt.Errorf("no stored run for ticket %q; stored tickets: %s",
				ticket, strings.Join(known, ", "))
		}
		return nil, fmt.Errorf("no stored run for ticket %q (the database is empty)", ticket)
	}
	return &runs[0], nil // Runs() is newest first
}

// Tickets lists the distinct tickets in the database.
func (s *Store) Tickets() ([]string, error) {
	rows, err := s.db.Query(`SELECT DISTINCT ticket FROM run ORDER BY ticket`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var t string
		if err := rows.Scan(&t); err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// RunVectorFor loads one run's classifier vector: every modifier of every
// decided classifier, zeros included, with the per-classifier confidence.
func (s *Store) RunVectorFor(runID int64) (*RunVector, error) {
	v := &RunVector{RunID: runID, Degrees: map[string]float64{}, Confidence: map[string]float64{}}
	err := s.db.QueryRow(`SELECT r.ticket, COALESCE(r.hostname,''), r.dir, r.collection_id,
	                             COALESCE(t.summary,''), COALESCE(t.resolution,'')
	                        FROM run r LEFT JOIN ticket t ON t.ticket = r.ticket
	                       WHERE r.id = ?`, runID).
		Scan(&v.Ticket, &v.Hostname, &v.Dir, &v.CollectionID, &v.Summary, &v.Resolution)
	if err != nil {
		return nil, err
	}
	rows, err := s.db.Query(`SELECT name, modifier, degree FROM modifier WHERE run_id = ?`, runID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var name, mod string
		var deg float64
		if err := rows.Scan(&name, &mod, &deg); err != nil {
			return nil, err
		}
		v.Degrees[name+"."+mod] = deg
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	crows, err := s.db.Query(`SELECT name, COALESCE(confidence,1) FROM classifier
	                           WHERE run_id = ? AND applicable = 1 AND unknown = 0`, runID)
	if err != nil {
		return nil, err
	}
	defer crows.Close()
	for crows.Next() {
		var name string
		var conf float64
		if err := crows.Scan(&name, &conf); err != nil {
			return nil, err
		}
		v.Confidence[name] = conf
	}
	return v, crows.Err()
}

// CurrentPackID reports the pack fingerprint of the newest run, which is the
// yardstick for whether an older run is stale.
func (s *Store) CurrentPackID() (string, error) {
	var id string
	err := s.db.QueryRow(`SELECT pack_id FROM run ORDER BY id DESC LIMIT 1`).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return id, err
}

// Packs lists the packs stored under a fingerprint.
func (s *Store) Packs(packID string) ([]Pack, error) {
	rows, err := s.db.Query(`SELECT kind, name, body FROM pack WHERE pack_id = ? ORDER BY kind, name`, packID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Pack
	for rows.Next() {
		var p Pack
		var body string
		if err := rows.Scan(&p.Kind, &p.Name, &body); err != nil {
			return nil, err
		}
		p.Body = []byte(body)
		out = append(out, p)
	}
	return out, rows.Err()
}

// ---------------------------------------------------------------------------
// replies: what stage #5 said
// ---------------------------------------------------------------------------

// Reply is one stage #5 outcome for a ticket.
type Reply struct {
	ID         int64    `json:"id"`
	Ticket     string   `json:"ticket"`
	CreatedAt  string   `json:"created_at"`
	Decision   string   `json:"decision"`
	Provider   string   `json:"provider,omitempty"`
	Model      string   `json:"model,omitempty"`
	Precedents []string `json:"precedents,omitempty"`
	RunIDs     []int64  `json:"run_ids,omitempty"`
	Brief      string   `json:"brief"`
	Text       string   `json:"text,omitempty"`
}

// SaveReply records a stage #5 outcome and returns its id.
func (s *Store) SaveReply(r Reply) (int64, error) {
	if _, err := s.db.Exec(replyTableSQL); err != nil {
		return 0, fmt.Errorf("creating the reply table: %w", err)
	}
	prec, err := json.Marshal(r.Precedents)
	if err != nil {
		return 0, err
	}
	runs, err := json.Marshal(r.RunIDs)
	if err != nil {
		return 0, err
	}
	res, err := s.db.Exec(`INSERT INTO reply
		(ticket, created_at, decision, provider, model, precedents, run_ids, brief, text)
		VALUES (?,?,?,?,?,?,?,?,?)`,
		r.Ticket, now(), r.Decision, nullStr(r.Provider), nullStr(r.Model),
		string(prec), string(runs), r.Brief, nullStr(r.Text))
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

// Replies lists a ticket's recorded replies, newest first. A database that
// has never recorded one has no reply table, which is not an error.
func (s *Store) Replies(ticket string) ([]Reply, error) {
	var n int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name='reply'`).Scan(&n); err != nil || n == 0 {
		return nil, err
	}
	rows, err := s.db.Query(`SELECT id, ticket, created_at, decision, COALESCE(provider,''), COALESCE(model,''),
		COALESCE(precedents,'[]'), COALESCE(run_ids,'[]'), brief, COALESCE(text,'')
		FROM reply WHERE ticket = ? ORDER BY id DESC`, ticket)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Reply
	for rows.Next() {
		var r Reply
		var prec, runs string
		if err := rows.Scan(&r.ID, &r.Ticket, &r.CreatedAt, &r.Decision, &r.Provider, &r.Model,
			&prec, &runs, &r.Brief, &r.Text); err != nil {
			return nil, err
		}
		if err := json.Unmarshal([]byte(prec), &r.Precedents); err != nil {
			return nil, err
		}
		if err := json.Unmarshal([]byte(runs), &r.RunIDs); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// ---------------------------------------------------------------------------
// evidence: what each classifier's verdict rested on
// ---------------------------------------------------------------------------

// evidenceTableSQL is created on first write, like actionTableSQL. One row
// per run: the evidence of every decided classifier, as gzipped JSON. The
// series in it are already thinned (classify.MaxEvidencePoints), and the
// windows were computed at full resolution before that.
const evidenceTableSQL = `CREATE TABLE IF NOT EXISTS evidence (
  run_id INTEGER PRIMARY KEY REFERENCES run(id) ON DELETE CASCADE,
  body   BLOB NOT NULL
)`

// SaveEvidence records the evidence behind a run's classifier verdicts, so a
// stored ticket can say why its clusters matched long after the capture is
// gone.
func (s *Store) SaveEvidence(runID int64, evs []*classify.Evidence) error {
	if _, err := s.db.Exec(evidenceTableSQL); err != nil {
		return fmt.Errorf("creating the evidence table: %w", err)
	}
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	if err := json.NewEncoder(gz).Encode(evs); err != nil {
		return err
	}
	if err := gz.Close(); err != nil {
		return err
	}
	_, err := s.db.Exec(`INSERT OR REPLACE INTO evidence(run_id, body) VALUES (?, ?)`, runID, buf.Bytes())
	return err
}

// Evidence reads a run's classifier evidence, by classifier name. A run
// stored before evidence was recorded has none, which is not an error.
func (s *Store) Evidence(runID int64) (map[string]*classify.Evidence, error) {
	var n int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name='evidence'`).Scan(&n); err != nil || n == 0 {
		return nil, err
	}
	var body []byte
	err := s.db.QueryRow(`SELECT body FROM evidence WHERE run_id = ?`, runID).Scan(&body)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	gz, err := gzip.NewReader(bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	defer gz.Close()
	var evs []*classify.Evidence
	if err := json.NewDecoder(gz).Decode(&evs); err != nil {
		return nil, err
	}
	out := make(map[string]*classify.Evidence, len(evs))
	for _, e := range evs {
		out[e.Classifier] = e
	}
	return out, nil
}

// ---------------------------------------------------------------------------
// attachments: what kind of capture a run analysed, and when it looked
// ---------------------------------------------------------------------------

// attachmentTableSQL is created on first write. One row per run.
const attachmentTableSQL = `CREATE TABLE IF NOT EXISTS attachment (
  run_id    INTEGER PRIMARY KEY REFERENCES run(id) ON DELETE CASCADE,
  kind      TEXT NOT NULL,
  name      TEXT NOT NULL DEFAULT '',
  span_from TEXT,
  span_to   TEXT,
  zoned     INTEGER NOT NULL DEFAULT 0
)`

// Attachment describes the capture a run analysed.
type Attachment struct {
	Kind     string
	Name     string
	From, To time.Time
	Zoned    bool
}

// SaveAttachment records what a run analysed. A ticket's attachments are
// read together (see cluster.Combine), and that needs their kinds.
func (s *Store) SaveAttachment(runID int64, a Attachment) error {
	if _, err := s.db.Exec(attachmentTableSQL); err != nil {
		return fmt.Errorf("creating the attachment table: %w", err)
	}
	ts := func(t time.Time) any {
		if t.IsZero() {
			return nil
		}
		return t.Format(time.RFC3339Nano)
	}
	_, err := s.db.Exec(`INSERT OR REPLACE INTO attachment(run_id, kind, name, span_from, span_to, zoned)
	                     VALUES (?, ?, ?, ?, ?, ?)`, runID, a.Kind, a.Name, ts(a.From), ts(a.To), a.Zoned)
	return err
}

func (s *Store) loadAttachments(byID map[int64]*RunVector) error {
	for _, v := range byID {
		v.Kind = "pt-stalk"
	}
	var n int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name='attachment'`).Scan(&n); err != nil || n == 0 {
		return err
	}
	rows, err := s.db.Query(`SELECT run_id, kind, COALESCE(span_from,''), COALESCE(span_to,''), zoned FROM attachment`)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var id int64
		var kind, from, to string
		var zoned bool
		if err := rows.Scan(&id, &kind, &from, &to, &zoned); err != nil {
			return err
		}
		v := byID[id]
		if v == nil {
			continue
		}
		v.Kind, v.SpanZoned = kind, zoned
		v.SpanFrom, _ = time.Parse(time.RFC3339Nano, from)
		v.SpanTo, _ = time.Parse(time.RFC3339Nano, to)
	}
	return rows.Err()
}

// Forgotten is what DeleteTicket removed.
type Forgotten struct {
	Runs    int  `json:"runs"`
	Replies int  `json:"replies"`
	Note    bool `json:"note"`
}

// DeleteTicket removes a ticket from the history: its runs, with everything
// stored for them (features, verdicts, evidence, actions, attachments), the
// replies drafted for it, and its summary and resolution. It is one
// transaction: a ticket is either there whole or gone.
func (s *Store) DeleteTicket(ticket string) (Forgotten, error) {
	var f Forgotten
	if ticket == "" {
		return f, errors.New("no ticket")
	}
	// A history written before replies were saved has no reply table; it
	// is created on first write, and removing a ticket is one.
	if _, err := s.db.Exec(replyTableSQL); err != nil {
		return f, err
	}
	tx, err := s.db.Begin()
	if err != nil {
		return f, err
	}
	defer tx.Rollback()
	count := func(q string) (int, error) {
		res, err := tx.Exec(q, ticket)
		if err != nil {
			return 0, err
		}
		n, err := res.RowsAffected()
		return int(n), err
	}
	if f.Runs, err = count(`DELETE FROM run WHERE ticket=?`); err != nil {
		return f, err
	}
	if f.Replies, err = count(`DELETE FROM reply WHERE ticket=?`); err != nil {
		return f, err
	}
	n, err := count(`DELETE FROM ticket WHERE ticket=?`)
	if err != nil {
		return f, err
	}
	f.Note = n > 0
	if f.Runs == 0 && f.Replies == 0 && !f.Note {
		return f, fmt.Errorf("no ticket %q in the history", ticket)
	}
	return f, tx.Commit()
}
