// Package casework works a support case with agents, the way an engineer
// would: read what ASH computed, form hypotheses, check each one against the
// data, ask the customer for what is missing, and draft a reply.
//
// A case is a graph. The goal is the customer's problem; the planner hangs
// hypotheses off it and assigns intents -- one bounded piece of checking
// each -- to workers; workers record facts with the evidence they rest on,
// and findings that confirm or refute a hypothesis; the engineer adds hints;
// the reporter turns the lot into a draft. Every step an agent takes is kept
// as activity, which is both the audit trail and what workers search to
// build on each other's observations.
//
// Nothing here posts to a ticket. The draft is for the engineer.
package casework

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	_ "modernc.org/sqlite"
)

// Case statuses.
const (
	StatusNew           = "new"
	StatusAnalysing     = "analysing"
	StatusDeclined      = "declined"
	StatusInvestigating = "investigating"
	StatusReporting     = "reporting"
	StatusDrafted       = "drafted"
	StatusIdle          = "idle"
	StatusStopped       = "stopped"
	StatusFailed        = "failed"
)

// Node kinds.
const (
	KindGoal        = "goal"
	KindHypothesis  = "hypothesis"
	KindIntent      = "intent"
	KindFact        = "fact"
	KindFinding     = "finding"
	KindHint        = "hint"
	KindDataRequest = "data_request"
	KindDraft       = "draft"
)

// Case is one support case being worked.
type Case struct {
	ID         int64      `json:"id"`
	Ticket     string     `json:"ticket"`
	Title      string     `json:"title"`
	Dir        string     `json:"dir"`
	Question   string     `json:"question,omitempty"`
	TicketText string     `json:"ticket_text,omitempty"`
	Status     string     `json:"status"`
	Decision   string     `json:"decision,omitempty"`
	Reasons    []string   `json:"reasons,omitempty"`
	Brief      string     `json:"brief,omitempty"`
	Draft      string     `json:"draft,omitempty"`
	DraftMeta  *DraftMeta `json:"draft_meta,omitempty"`
	Todo       []TodoItem `json:"todo"`
	Anyway     bool       `json:"anyway"`
	Error      string     `json:"error,omitempty"`
	Created    time.Time  `json:"created"`
	Updated    time.Time  `json:"updated"`
}

// DraftMeta is what is known about the current draft.
type DraftMeta struct {
	Provider   string    `json:"provider"`
	Model      string    `json:"model"`
	Revisions  int       `json:"revisions,omitempty"`
	Unresolved []string  `json:"unresolved,omitempty"`
	Tokens     int       `json:"tokens,omitempty"`
	At         time.Time `json:"at"`
	Truncated  bool      `json:"truncated,omitempty"`
	// Basis is what the draft rests on: "diagnosis" when a hypothesis was
	// confirmed, "no_diagnosis" when none was and the draft says so.
	Basis     string   `json:"basis,omitempty"`
	Confirmed []string `json:"confirmed,omitempty"`
}

// TodoItem is one step of the planner's list, which outlives each planner
// session: the planner wakes fresh every time, and the list is how it keeps
// a dependent sequence of checks in order.
type TodoItem struct {
	Step   int    `json:"step"`
	Title  string `json:"title"`
	Status string `json:"status"` // pending, in_progress, done, blocked, dropped
	// Needs is what must be known before this step can start.
	Needs string `json:"needs,omitempty"`
	// Intent is the intent running the step, once assigned.
	Intent int64 `json:"intent,omitempty"`
}

// Node is one vertex of the case graph.
type Node struct {
	ID      int64           `json:"id"`
	Case    int64           `json:"case_id"`
	Kind    string          `json:"kind"`
	Title   string          `json:"title"`
	Body    string          `json:"body,omitempty"`
	Status  string          `json:"status,omitempty"`
	Parent  int64           `json:"parent,omitempty"`
	Author  string          `json:"author"`
	Data    json.RawMessage `json:"data,omitempty"`
	Created time.Time       `json:"created"`
	Updated time.Time       `json:"updated"`
}

// Edge links two nodes: spawns, tests, yields, supports, contradicts,
// proves, refutes, answers.
type Edge struct {
	Src int64  `json:"src"`
	Dst int64  `json:"dst"`
	Rel string `json:"rel"`
}

// Activity is one step of an agent's work.
type Activity struct {
	ID     int64           `json:"id"`
	Case   int64           `json:"case_id"`
	Intent int64           `json:"intent_id,omitempty"`
	Role   string          `json:"role"`
	Kind   string          `json:"kind"`
	Text   string          `json:"text"`
	Data   json.RawMessage `json:"data,omitempty"`
	At     time.Time       `json:"at"`
}

// ChatMessage is one line of the conversation between engineer and case.
type ChatMessage struct {
	ID   int64     `json:"id"`
	Case int64     `json:"case_id"`
	Who  string    `json:"who"` // engineer, ash
	Text string    `json:"text"`
	At   time.Time `json:"at"`
}

const schema = `
CREATE TABLE IF NOT EXISTS cases (
  id          INTEGER PRIMARY KEY,
  ticket      TEXT NOT NULL DEFAULT '',
  title       TEXT NOT NULL DEFAULT '',
  dir         TEXT NOT NULL DEFAULT '',
  question    TEXT NOT NULL DEFAULT '',
  ticket_text TEXT NOT NULL DEFAULT '',
  status      TEXT NOT NULL,
  decision    TEXT NOT NULL DEFAULT '',
  reasons     TEXT NOT NULL DEFAULT '[]',
  brief       TEXT NOT NULL DEFAULT '',
  draft       TEXT NOT NULL DEFAULT '',
  draft_meta  TEXT NOT NULL DEFAULT '',
  todo        TEXT NOT NULL DEFAULT '[]',
  anyway      INTEGER NOT NULL DEFAULT 0,
  error       TEXT NOT NULL DEFAULT '',
  created     TEXT NOT NULL,
  updated     TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS nodes (
  id      INTEGER PRIMARY KEY,
  case_id INTEGER NOT NULL REFERENCES cases(id) ON DELETE CASCADE,
  kind    TEXT NOT NULL,
  title   TEXT NOT NULL,
  body    TEXT NOT NULL DEFAULT '',
  status  TEXT NOT NULL DEFAULT '',
  parent  INTEGER NOT NULL DEFAULT 0,
  author  TEXT NOT NULL DEFAULT '',
  data    TEXT NOT NULL DEFAULT '',
  created TEXT NOT NULL,
  updated TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS nodes_case ON nodes(case_id, kind);
CREATE TABLE IF NOT EXISTS edges (
  case_id INTEGER NOT NULL REFERENCES cases(id) ON DELETE CASCADE,
  src     INTEGER NOT NULL,
  dst     INTEGER NOT NULL,
  rel     TEXT NOT NULL,
  PRIMARY KEY (case_id, src, dst, rel)
);
CREATE TABLE IF NOT EXISTS activity (
  id        INTEGER PRIMARY KEY,
  case_id   INTEGER NOT NULL REFERENCES cases(id) ON DELETE CASCADE,
  intent_id INTEGER NOT NULL DEFAULT 0,
  role      TEXT NOT NULL,
  kind      TEXT NOT NULL,
  text      TEXT NOT NULL,
  data      TEXT NOT NULL DEFAULT '',
  at        TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS activity_case ON activity(case_id, id);
CREATE TABLE IF NOT EXISTS chat (
  id      INTEGER PRIMARY KEY,
  case_id INTEGER NOT NULL REFERENCES cases(id) ON DELETE CASCADE,
  who     TEXT NOT NULL,
  text    TEXT NOT NULL,
  at      TEXT NOT NULL
);
`

// Store keeps cases in SQLite.
type Store struct {
	db   *sql.DB
	Path string
}

// Open opens or creates the case database.
func Open(path string) (*Store, error) {
	if path == "" {
		return nil, errors.New("no case database path")
	}
	db, err := sql.Open("sqlite", path+"?_pragma=busy_timeout(10000)&_pragma=foreign_keys(1)&_pragma=journal_mode(WAL)")
	if err != nil {
		return nil, err
	}
	if _, err := db.Exec(schema); err != nil {
		db.Close()
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return &Store{db: db, Path: path}, nil
}

// Close closes the database.
func (s *Store) Close() error { return s.db.Close() }

func now() string { return time.Now().UTC().Format(time.RFC3339Nano) }

func parseTime(s string) time.Time {
	t, _ := time.Parse(time.RFC3339Nano, s)
	return t
}

func js(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}

// CreateCase stores a new case.
func (s *Store) CreateCase(c *Case) error {
	if c.Status == "" {
		c.Status = StatusNew
	}
	if c.Todo == nil {
		c.Todo = []TodoItem{}
	}
	t := now()
	res, err := s.db.Exec(`INSERT INTO cases (ticket, title, dir, question, ticket_text, status, anyway, todo, created, updated)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		c.Ticket, c.Title, c.Dir, c.Question, c.TicketText, c.Status, c.Anyway, js(c.Todo), t, t)
	if err != nil {
		return err
	}
	c.ID, _ = res.LastInsertId()
	c.Created, c.Updated = parseTime(t), parseTime(t)
	return nil
}

const caseCols = `id, ticket, title, dir, question, ticket_text, status, decision, reasons, brief, draft, draft_meta, todo, anyway, error, created, updated`

func scanCase(row interface{ Scan(...any) error }) (*Case, error) {
	var c Case
	var reasons, meta, todo, created, updated string
	if err := row.Scan(&c.ID, &c.Ticket, &c.Title, &c.Dir, &c.Question, &c.TicketText, &c.Status, &c.Decision,
		&reasons, &c.Brief, &c.Draft, &meta, &todo, &c.Anyway, &c.Error, &created, &updated); err != nil {
		return nil, err
	}
	json.Unmarshal([]byte(reasons), &c.Reasons)
	json.Unmarshal([]byte(todo), &c.Todo)
	if c.Todo == nil {
		c.Todo = []TodoItem{}
	}
	if meta != "" {
		c.DraftMeta = &DraftMeta{}
		json.Unmarshal([]byte(meta), c.DraftMeta)
	}
	c.Created, c.Updated = parseTime(created), parseTime(updated)
	return &c, nil
}

// ErrNotFound is returned for a case that does not exist.
var ErrNotFound = errors.New("no such case")

// Case reads one case.
func (s *Store) Case(id int64) (*Case, error) {
	c, err := scanCase(s.db.QueryRow(`SELECT `+caseCols+` FROM cases WHERE id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	return c, err
}

// Cases lists the cases, newest first, without their long text.
func (s *Store) Cases() ([]*Case, error) {
	rows, err := s.db.Query(`SELECT ` + caseCols + ` FROM cases ORDER BY id DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*Case
	for rows.Next() {
		c, err := scanCase(rows)
		if err != nil {
			return nil, err
		}
		c.Brief, c.TicketText = "", ""
		if len(c.Draft) > 400 {
			c.Draft = c.Draft[:400] + "…"
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// SaveCase writes a case's mutable fields back.
func (s *Store) SaveCase(c *Case) error {
	meta := ""
	if c.DraftMeta != nil {
		meta = js(c.DraftMeta)
	}
	if c.Todo == nil {
		c.Todo = []TodoItem{}
	}
	t := now()
	_, err := s.db.Exec(`UPDATE cases SET ticket=?, title=?, dir=?, question=?, ticket_text=?, status=?, decision=?, reasons=?,
		brief=?, draft=?, draft_meta=?, todo=?, anyway=?, error=?, updated=? WHERE id=?`,
		c.Ticket, c.Title, c.Dir, c.Question, c.TicketText, c.Status, c.Decision, js(c.Reasons), c.Brief, c.Draft, meta,
		js(c.Todo), c.Anyway, c.Error, t, c.ID)
	c.Updated = parseTime(t)
	return err
}

// DeleteCase removes a case and everything recorded about it.
func (s *Store) DeleteCase(id int64) error {
	_, err := s.db.Exec(`DELETE FROM cases WHERE id = ?`, id)
	return err
}

// AddNode stores a node and returns its id.
func (s *Store) AddNode(n *Node) error {
	t := now()
	data := ""
	if len(n.Data) > 0 {
		data = string(n.Data)
	}
	res, err := s.db.Exec(`INSERT INTO nodes (case_id, kind, title, body, status, parent, author, data, created, updated)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`, n.Case, n.Kind, n.Title, n.Body, n.Status, n.Parent, n.Author, data, t, t)
	if err != nil {
		return err
	}
	n.ID, _ = res.LastInsertId()
	n.Created, n.Updated = parseTime(t), parseTime(t)
	if n.Parent != 0 {
		rel := "spawns"
		switch n.Kind {
		case KindFact:
			rel = "yields"
		case KindFinding:
			rel = "concludes"
		}
		s.AddEdge(n.Case, n.Parent, n.ID, rel)
	}
	return nil
}

// UpdateNode writes a node's status, body and data back.
func (s *Store) UpdateNode(n *Node) error {
	t := now()
	data := ""
	if len(n.Data) > 0 {
		data = string(n.Data)
	}
	_, err := s.db.Exec(`UPDATE nodes SET title=?, body=?, status=?, data=?, updated=? WHERE id=? AND case_id=?`,
		n.Title, n.Body, n.Status, data, t, n.ID, n.Case)
	n.Updated = parseTime(t)
	return err
}

func scanNode(row interface{ Scan(...any) error }) (*Node, error) {
	var n Node
	var data, created, updated string
	if err := row.Scan(&n.ID, &n.Case, &n.Kind, &n.Title, &n.Body, &n.Status, &n.Parent, &n.Author, &data, &created, &updated); err != nil {
		return nil, err
	}
	if data != "" {
		n.Data = json.RawMessage(data)
	}
	n.Created, n.Updated = parseTime(created), parseTime(updated)
	return &n, nil
}

const nodeCols = `id, case_id, kind, title, body, status, parent, author, data, created, updated`

// Node reads one node of a case.
func (s *Store) Node(caseID, id int64) (*Node, error) {
	n, err := scanNode(s.db.QueryRow(`SELECT `+nodeCols+` FROM nodes WHERE case_id = ? AND id = ?`, caseID, id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("case %d has no node %d", caseID, id)
	}
	return n, err
}

// Nodes lists a case's nodes, optionally of some kinds only, oldest first.
func (s *Store) Nodes(caseID int64, kinds ...string) ([]*Node, error) {
	q := `SELECT ` + nodeCols + ` FROM nodes WHERE case_id = ?`
	args := []any{caseID}
	if len(kinds) > 0 {
		q += ` AND kind IN (?` + strings.Repeat(",?", len(kinds)-1) + `)`
		for _, k := range kinds {
			args = append(args, k)
		}
	}
	rows, err := s.db.Query(q+` ORDER BY id`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*Node
	for rows.Next() {
		n, err := scanNode(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, n)
	}
	return out, rows.Err()
}

// AddEdge links two nodes; a link that exists already is kept.
func (s *Store) AddEdge(caseID, src, dst int64, rel string) error {
	_, err := s.db.Exec(`INSERT OR IGNORE INTO edges (case_id, src, dst, rel) VALUES (?, ?, ?, ?)`, caseID, src, dst, rel)
	return err
}

// Edges lists a case's edges.
func (s *Store) Edges(caseID int64) ([]Edge, error) {
	rows, err := s.db.Query(`SELECT src, dst, rel FROM edges WHERE case_id = ? ORDER BY src, dst`, caseID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Edge{}
	for rows.Next() {
		var e Edge
		if err := rows.Scan(&e.Src, &e.Dst, &e.Rel); err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// AddActivity records one step.
func (s *Store) AddActivity(a *Activity) error {
	t := now()
	data := ""
	if len(a.Data) > 0 {
		data = string(a.Data)
	}
	res, err := s.db.Exec(`INSERT INTO activity (case_id, intent_id, role, kind, text, data, at) VALUES (?, ?, ?, ?, ?, ?, ?)`,
		a.Case, a.Intent, a.Role, a.Kind, a.Text, data, t)
	if err != nil {
		return err
	}
	a.ID, _ = res.LastInsertId()
	a.At = parseTime(t)
	return nil
}

// ActivityQuery selects activity.
type ActivityQuery struct {
	After  int64
	Intent int64
	// Search keeps steps whose text or data contains every word.
	Search string
	// ExcludeIntent drops one intent's steps: a worker searching others'.
	ExcludeIntent int64
	// Kinds keeps only these kinds.
	Kinds []string
	Limit int
}

// Activity lists a case's activity, oldest first.
func (s *Store) Activity(caseID int64, q ActivityQuery) ([]*Activity, error) {
	sqlq := `SELECT id, case_id, intent_id, role, kind, text, data, at FROM activity WHERE case_id = ? AND id > ?`
	args := []any{caseID, q.After}
	if q.Intent != 0 {
		sqlq += ` AND intent_id = ?`
		args = append(args, q.Intent)
	}
	if q.ExcludeIntent != 0 {
		sqlq += ` AND intent_id != ?`
		args = append(args, q.ExcludeIntent)
	}
	if len(q.Kinds) > 0 {
		sqlq += ` AND kind IN (?` + strings.Repeat(",?", len(q.Kinds)-1) + `)`
		for _, k := range q.Kinds {
			args = append(args, k)
		}
	}
	for _, w := range strings.Fields(q.Search) {
		sqlq += ` AND (instr(lower(text), ?) > 0 OR instr(lower(data), ?) > 0)`
		w = strings.ToLower(w)
		args = append(args, w, w)
	}
	limit := q.Limit
	if limit <= 0 {
		limit = 5000
	}
	sqlq += ` ORDER BY id LIMIT ?`
	args = append(args, limit)
	rows, err := s.db.Query(sqlq, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []*Activity{}
	for rows.Next() {
		var a Activity
		var data, at string
		if err := rows.Scan(&a.ID, &a.Case, &a.Intent, &a.Role, &a.Kind, &a.Text, &data, &at); err != nil {
			return nil, err
		}
		if data != "" {
			a.Data = json.RawMessage(data)
		}
		a.At = parseTime(at)
		out = append(out, &a)
	}
	return out, rows.Err()
}

// AddChat records one chat message.
func (s *Store) AddChat(m *ChatMessage) error {
	t := now()
	res, err := s.db.Exec(`INSERT INTO chat (case_id, who, text, at) VALUES (?, ?, ?, ?)`, m.Case, m.Who, m.Text, t)
	if err != nil {
		return err
	}
	m.ID, _ = res.LastInsertId()
	m.At = parseTime(t)
	return nil
}

// Chat lists a case's conversation, oldest first.
func (s *Store) Chat(caseID int64) ([]*ChatMessage, error) {
	rows, err := s.db.Query(`SELECT id, case_id, who, text, at FROM chat WHERE case_id = ? ORDER BY id`, caseID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []*ChatMessage{}
	for rows.Next() {
		var m ChatMessage
		var at string
		if err := rows.Scan(&m.ID, &m.Case, &m.Who, &m.Text, &at); err != nil {
			return nil, err
		}
		m.At = parseTime(at)
		out = append(out, &m)
	}
	return out, rows.Err()
}

// SkillUse is how often agents loaded a skill.
type SkillUse struct {
	Loads int       `json:"loads"`
	Cases int       `json:"cases"`
	Last  time.Time `json:"last"`
}

// SkillUsage counts skill loads across every case.
func (s *Store) SkillUsage() (map[string]SkillUse, error) {
	rows, err := s.db.Query(`SELECT substr(text, 14), COUNT(*), COUNT(DISTINCT case_id), MAX(at)
		FROM activity WHERE kind = 'skill' AND text LIKE 'loaded skill %' GROUP BY 1`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]SkillUse{}
	for rows.Next() {
		var name, last string
		var u SkillUse
		if err := rows.Scan(&name, &u.Loads, &u.Cases, &last); err != nil {
			return nil, err
		}
		u.Last = parseTime(last)
		out[name] = u
	}
	return out, rows.Err()
}
