package queries

import (
	"regexp"
	"strconv"
	"strings"
)

// Traits are what a statement's text says about it, before anything about
// how it ran: what kind of statement it is, and the shapes the manual
// warns about. They are read once per distinct statement.
type Traits struct {
	// Verb is the statement's first keyword, lower case: select, update,
	// alter, ... ; "" when the text is empty.
	Verb string
	// Kind groups verbs: read, write, ddl, lock, backup, txn, admin, other.
	Kind string
	// DDL is the schema change's kind: alter, create_index, drop_index,
	// drop_table, truncate, optimize, analyze, repair, rename,
	// create_table, create_select; "" for anything else.
	DDL string
	// AlterOps are what an ALTER TABLE does: add_column, drop_column,
	// modify_column, add_index, drop_index, primary_key, rebuild, charset,
	// partition, rename, other.
	AlterOps []string
	// Algorithm and Lock are the ALTER's ALGORITHM= and LOCK= clauses.
	Algorithm, Lock string

	LockingRead     bool // SELECT ... FOR UPDATE / FOR SHARE / LOCK IN SHARE MODE
	SkipLocked      bool // ... NOWAIT or SKIP LOCKED
	InsertSelect    bool // INSERT/REPLACE ... SELECT: shared locks on the rows read
	NoWhere         bool // UPDATE or DELETE with no WHERE: every row
	LimitNoOrder    bool // UPDATE or DELETE ... LIMIT without ORDER BY
	LeadingWildcard bool // LIKE '%...': no index range
	OrderByRand     bool
	SelectStar      bool
	CountStar       bool // SELECT COUNT(*) with no WHERE
	InSubquery      bool // IN (SELECT ...)
	// DMLSubquery is an UPDATE or DELETE filtered by IN/EXISTS (SELECT
	// ...): before 8.0.21 such statements cannot use a semijoin, and the
	// subquery may run once per row.
	DMLSubquery bool
	// Rebuild is a schema change that rebuilds the table even when it runs
	// in place: a column's type, the primary key, the character set, the
	// engine or row format, partitioning, OPTIMIZE. It reads and writes the
	// whole table and, for a COPY, blocks writes throughout.
	Rebuild          bool
	Sleep            bool // SLEEP() in the statement
	GetLock          bool // GET_LOCK()
	LockTables       bool // LOCK TABLES
	GlobalReadLock   bool // FLUSH TABLES WITH READ LOCK
	BackupLock       bool // LOCK INSTANCE FOR BACKUP / LOCK TABLES FOR BACKUP
	Flush            bool // FLUSH TABLES (any form)
	DumpScan         bool // a logical dump's table scan (mysqldump, mydumper)
	SchemaChangeTool string
	LoadData         bool
	XA               bool
	InList           int // literals in the largest IN (...) list
	Offset           int // the LIMIT's offset
	ValuesRows       int // rows in a multi-row VALUES list
	// Truncated is set when the text was cut short (the processlist keeps
	// a few kilobytes): the counts above are then lower bounds.
	Truncated bool
}

var (
	leadComment = regexp.MustCompile(`(?s)^\s*(?:/\*.*?\*/\s*|--[^\n]*\n\s*|#[^\n]*\n\s*)*`)
	anyComment  = regexp.MustCompile(`(?s)/\*[^!].*?\*/|/\*\*/|--[ \t][^\n]*|#[^\n]*`)
	strLit      = regexp.MustCompile(`'(?:[^'\\]|\\.|'')*'?|"(?:[^"\\]|\\.|"")*"?`)
	wordRe      = regexp.MustCompile(`^[a-z_]+`)
	spaceRe     = regexp.MustCompile(`\s+`)

	lockingRe   = regexp.MustCompile(`\bfor\s+(update|share)\b|\block\s+in\s+share\s+mode\b`)
	skipRe      = regexp.MustCompile(`\b(nowait|skip\s+locked)\b`)
	selectRe    = regexp.MustCompile(`\bselect\b`)
	whereRe     = regexp.MustCompile(`\bwhere\b`)
	limitRe     = regexp.MustCompile(`\blimit\s+\d+`)
	orderRe     = regexp.MustCompile(`\border\s+by\b`)
	randRe      = regexp.MustCompile(`\border\s+by\s+rand\s*\(`)
	starRe      = regexp.MustCompile(`^select\s+(distinct\s+)?(\w+\.)?\*`)
	countRe     = regexp.MustCompile(`^select\s+count\s*\(\s*(\*|1)\s*\)`)
	inSubRe     = regexp.MustCompile(`\bin\s*\(\s*select\b`)
	dmlSubRe    = regexp.MustCompile(`\b(in|exists)\s*\(\s*select\b`)
	sleepRe     = regexp.MustCompile(`\bsleep\s*\(`)
	getLockRe   = regexp.MustCompile(`\bget_lock\s*\(`)
	lockTblRe   = regexp.MustCompile(`^lock\s+tables?\b`)
	ftwrlRe     = regexp.MustCompile(`^flush\s+(no_write_to_binlog\s+|local\s+)?tables?\b.*\bwith\s+read\s+lock\b`)
	backupRe    = regexp.MustCompile(`^lock\s+(instance|tables)\s+for\s+backup\b|^lock\s+binlog\s+for\s+backup\b`)
	flushTblRe  = regexp.MustCompile(`^flush\s+(no_write_to_binlog\s+|local\s+)?tables?\b`)
	dumpRe      = regexp.MustCompile(`(?i)^\s*select\s+/\*!40001\s+sql_no_cache\s*\*/\s+\*\s+from\b|/\*\s*mydumper\b`)
	ptoscRe     = regexp.MustCompile("(?i)pt-online-schema-change|`?_[\\w$]+_new`?\\s|\\b_[\\w$]+_new\\b|\\b_[\\w$]+_old\\b|pt_osc_")
	ghostRe     = regexp.MustCompile("(?i)\\b_[\\w$]+_(gho|ghc|del)\\b|gh-ost")
	loadRe      = regexp.MustCompile(`^load\s+(data|xml)\b`)
	inListRe    = regexp.MustCompile(`\bin\s*\(([^()]*)\)`)
	offsetRe    = regexp.MustCompile(`\blimit\s+(\d+)\s*,\s*\d+|\boffset\s+(\d+)`)
	valuesRe    = regexp.MustCompile(`\bvalues?\s*\(`)
	likeLeadRe  = regexp.MustCompile(`\blike\s+'%`)
	createIdxRe = regexp.MustCompile(`^create\s+(unique\s+|fulltext\s+|spatial\s+)?index\b`)
	dropIdxRe   = regexp.MustCompile(`^drop\s+index\b`)
	dropTblRe   = regexp.MustCompile(`^drop\s+(temporary\s+)?tables?\b`)
	createTblRe = regexp.MustCompile(`^create\s+(temporary\s+)?table\b`)
	algoRe      = regexp.MustCompile(`\balgorithm\s*=?\s*(instant|inplace|copy|default)\b`)
	lockClRe    = regexp.MustCompile(`\block\s*=?\s*(none|shared|exclusive|default)\b`)
	alterTblRe  = regexp.MustCompile(`^alter\s+(online\s+|ignore\s+)?table\b`)
	alterOps    = []struct {
		op string
		re *regexp.Regexp
	}{
		{"primary_key", regexp.MustCompile(`\b(add|drop)\s+(constraint\s+\S+\s+)?primary\s+key\b`)},
		{"add_index", regexp.MustCompile(`\badd\s+(unique\s+|fulltext\s+|spatial\s+)?(index|key|constraint)\b|\badd\s+unique\b`)},
		{"drop_index", regexp.MustCompile(`\bdrop\s+(index|key|foreign\s+key)\b`)},
		{"add_column", regexp.MustCompile(`\badd\s+(column\s+)?[\x60\w]+\s+(tinyint|smallint|mediumint|int|integer|bigint|decimal|numeric|float|double|bit|char|varchar|binary|varbinary|tinytext|text|mediumtext|longtext|blob|tinyblob|mediumblob|longblob|enum|set|date|datetime|timestamp|time|year|json|geometry|point)\b|\badd\s+column\b`)},
		{"drop_column", regexp.MustCompile(`\bdrop\s+(column\s+)?[\x60\w]+\s*(,|$)|\bdrop\s+column\b`)},
		{"modify_column", regexp.MustCompile(`\b(modify|change)\s+(column\s+)?[\x60\w]+`)},
		{"charset", regexp.MustCompile(`\bconvert\s+to\s+(character\s+set|charset)\b`)},
		{"rebuild", regexp.MustCompile(`\bengine\s*=|\bforce\b|\brow_format\s*=|\bkey_block_size\s*=`)},
		{"partition", regexp.MustCompile(`\b(partition\s+by|add\s+partition|drop\s+partition|reorganize\s+partition|truncate\s+partition|coalesce\s+partition|remove\s+partitioning|exchange\s+partition)\b`)},
		{"rename", regexp.MustCompile(`\brename\s+(to|as|column|index|key)\b`)},
		{"tablespace", regexp.MustCompile(`\b(discard|import)\s+tablespace\b`)},
	}
)

// normalize strips comments (keeping /*! version comments), replaces string
// literals with ” and lower-cases, so the trait patterns match keywords
// and never the data inside a literal. A LIKE pattern's leading % is kept,
// since it is the one literal that matters.
func normalize(q string) string {
	q = anyComment.ReplaceAllString(q, " ")
	q = strLit.ReplaceAllStringFunc(q, func(s string) string {
		if len(s) > 1 && s[1] == '%' {
			return "'%'"
		}
		return "''"
	})
	return strings.TrimSpace(spaceRe.ReplaceAllString(strings.ToLower(q), " "))
}

// Analyze reads a statement's traits from its text.
func Analyze(text string, truncated bool) Traits {
	t := Traits{Truncated: truncated}
	raw := text
	if strings.Contains(raw, "pt-online-schema-change") || ptoscRe.MatchString(raw) {
		t.SchemaChangeTool = "pt-online-schema-change"
	}
	if ghostRe.MatchString(raw) {
		t.SchemaChangeTool = "gh-ost"
	}
	t.DumpScan = dumpRe.MatchString(raw)
	q := normalize(leadComment.ReplaceAllString(raw, ""))
	t.Verb = wordRe.FindString(q)
	switch t.Verb {
	case "select", "with", "table", "values":
		t.Kind = "read"
	case "insert", "update", "delete", "replace", "load", "call", "do":
		t.Kind = "write"
	case "alter", "create", "drop", "truncate", "rename", "optimize", "analyze", "repair":
		t.Kind = "ddl"
	case "lock", "unlock", "flush":
		t.Kind = "lock"
	case "begin", "start", "commit", "rollback", "savepoint", "release", "xa", "set":
		t.Kind = "txn"
	case "show", "kill", "grant", "revoke", "use", "purge", "reset", "change", "install", "uninstall", "help", "explain", "describe", "desc":
		t.Kind = "admin"
	case "":
		t.Kind = ""
	default:
		t.Kind = "other"
	}

	switch {
	case alterTblRe.MatchString(q):
		t.DDL = "alter"
		for _, op := range alterOps {
			if op.re.MatchString(q) {
				t.AlterOps = append(t.AlterOps, op.op)
			}
		}
		if len(t.AlterOps) == 0 {
			t.AlterOps = []string{"other"}
		}
	case createIdxRe.MatchString(q):
		t.DDL = "create_index"
	case dropIdxRe.MatchString(q):
		t.DDL = "drop_index"
	case dropTblRe.MatchString(q):
		t.DDL = "drop_table"
	case t.Verb == "truncate":
		t.DDL = "truncate"
	case t.Verb == "optimize", t.Verb == "analyze", t.Verb == "repair", t.Verb == "rename":
		t.DDL = t.Verb
	case createTblRe.MatchString(q):
		t.DDL = "create_table"
		if selectRe.MatchString(q) {
			t.DDL = "create_select"
		}
	}
	if t.Kind != "ddl" {
		t.DDL = ""
	}
	if t.DDL == "alter" || t.DDL == "create_index" || t.DDL == "drop_index" {
		if m := algoRe.FindStringSubmatch(q); m != nil {
			t.Algorithm = m[1]
		}
		if m := lockClRe.FindStringSubmatch(q); m != nil {
			t.Lock = m[1]
		}
	}

	t.LockingRead = (t.Verb == "select" || t.Verb == "with") && lockingRe.MatchString(q)
	t.SkipLocked = t.LockingRead && skipRe.MatchString(q)
	t.InsertSelect = (t.Verb == "insert" || t.Verb == "replace") && selectRe.MatchString(q)
	if t.Verb == "update" || t.Verb == "delete" {
		// A truncated statement may have lost its WHERE.
		t.NoWhere = !whereRe.MatchString(q) && !truncated
		t.LimitNoOrder = limitRe.MatchString(q) && !orderRe.MatchString(q)
	}
	t.LeadingWildcard = likeLeadRe.MatchString(q)
	t.OrderByRand = randRe.MatchString(q)
	t.SelectStar = starRe.MatchString(q) && !t.DumpScan
	t.CountStar = countRe.MatchString(q) && !whereRe.MatchString(q)
	t.InSubquery = inSubRe.MatchString(q)
	t.DMLSubquery = (t.Verb == "update" || t.Verb == "delete") && dmlSubRe.MatchString(q)
	for _, op := range t.AlterOps {
		switch op {
		case "modify_column", "charset", "primary_key", "rebuild", "partition":
			t.Rebuild = true
		}
	}
	if t.DDL == "optimize" {
		t.Rebuild = true
	}
	t.Sleep = sleepRe.MatchString(q)
	t.GetLock = getLockRe.MatchString(q)
	t.LockTables = lockTblRe.MatchString(q)
	t.GlobalReadLock = ftwrlRe.MatchString(q)
	t.BackupLock = backupRe.MatchString(q)
	t.Flush = flushTblRe.MatchString(q)
	t.LoadData = loadRe.MatchString(q)
	t.XA = t.Verb == "xa"
	if t.GlobalReadLock || t.BackupLock || t.DumpScan {
		t.Kind = "backup"
	}

	for _, m := range inListRe.FindAllStringSubmatch(q, -1) {
		if strings.HasPrefix(strings.TrimSpace(m[1]), "select") {
			continue
		}
		if n := strings.Count(m[1], ",") + 1; n > t.InList {
			t.InList = n
		}
	}
	for _, m := range offsetRe.FindAllStringSubmatch(q, -1) {
		s := m[1]
		if s == "" {
			s = m[2]
		}
		if n, err := strconv.Atoi(s); err == nil && n > t.Offset {
			t.Offset = n
		}
	}
	if t.Verb == "insert" || t.Verb == "replace" {
		if loc := valuesRe.FindStringIndex(q); loc != nil {
			// One row is an ordinary INSERT, not a batch.
			if n := countTuples(q[loc[1]-1:]); n > 1 {
				t.ValuesRows = n
			}
		}
	}
	return t
}

// countTuples counts the top-level parenthesised tuples at the start of s,
// separated by commas: the rows of a VALUES list.
func countTuples(s string) int {
	n, depth := 0, 0
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '(':
			if depth == 0 {
				n++
			}
			depth++
		case ')':
			depth--
		case ' ', ',':
		default:
			if depth == 0 {
				return n
			}
		}
	}
	return n
}

// Flags names the traits worth an engineer's attention, as short words.
func (t Traits) Flags() []string {
	var f []string
	add := func(ok bool, s string) {
		if ok {
			f = append(f, s)
		}
	}
	add(t.DDL != "", "ddl:"+t.DDL)
	add(t.Algorithm == "copy", "algorithm=copy")
	add(t.Rebuild, "rebuilds_table")
	add(t.SchemaChangeTool != "", "osc:"+t.SchemaChangeTool)
	add(t.Kind == "backup", "backup")
	add(t.NoWhere, "no_where")
	add(t.LimitNoOrder, "limit_without_order")
	add(t.LockingRead, "locking_read")
	add(t.InsertSelect, "insert_select")
	add(t.DDL == "create_select", "create_select")
	add(t.LeadingWildcard, "leading_wildcard")
	add(t.OrderByRand, "order_by_rand")
	add(t.CountStar, "count_all")
	add(t.InSubquery && !t.DMLSubquery, "in_subquery")
	add(t.DMLSubquery, "dml_subquery")
	add(t.Sleep, "sleep")
	add(t.GetLock, "get_lock")
	add(t.LockTables, "lock_tables")
	add(t.GlobalReadLock, "global_read_lock")
	add(t.LoadData, "load_data")
	add(t.XA, "xa")
	add(t.InList >= 1000, "large_in_list")
	add(t.Offset >= 10000, "large_offset")
	add(t.ValuesRows >= 1000, "large_batch")
	return f
}
