# ASH feature rules — schema reference

A rule pack is one JSON file in this directory:

```json
{
  "pack": "os-cpu",
  "description": "one line about the group",
  "features": [ { /* rule */ } ]
}
```

Packs load in file-name order, which is why the files are numbered. Feature
names must be unique across every pack; `ashx validate` enforces that, along
with regex compilation, unknown source kinds and expressions that reference
features nobody declares.

## The rule

| field     | required | meaning |
|-----------|----------|---------|
| `name`    | yes | Dotted feature name, e.g. `mysql.status.Threads_running`. The name is the API: classifiers and clusters refer to it. |
| `type`    | yes | One of the five feature types below. |
| `unit`    | no  | Free-form unit (`bytes`, `percent`, `ms`, `queries/s`). Never parsed, always reported. |
| `doc`     | no  | Why the feature matters. This is the text a model reads, so it says what the number *means*, not where it came from. |
| `tags`    | no  | Selection labels: `io`, `saturation`, `innodb`, `galera`, `anomaly`, … |
| `enum`    | for `enum` | `{ "name", "values", "multi", "open" }` — see below. |
| `bulk`    | no  | Skip unless explicitly selected. Used by wildcard rules that would otherwise emit hundreds of series. |
| `counter` | no  | Documents that the raw value is a monotonic counter and the interesting quantity is its derivative (`.slope`). |
| `source`  | yes | The extraction recipe. |
| `sources` | no  | Alternative recipes, tried in order when `source` yields nothing: the same quantity read from another kind of capture, such as a PMM dump. Classifiers never know which one answered. |

### One feature, several inputs

A feature is a quantity, not a file format. `mysql.status.Threads_running` is
read from `mysqladmin` in a pt-stalk capture and from
`mysql_global_status_threads_running` in a PMM dump. Everything above the
feature layer -- classifiers, clusters, obvious actions -- is the same for
both:

```json
{ "name": "mysql.status.Threads_running", "type": "timeseries",
  "source":  { "kind": "boxtable", "file": "*-mysqladmin", "key": "Threads_running" },
  "sources": [{ "kind": "vm", "metric": "mysql_global_status_threads_running" }] }
```

Write an alternative in the unit the primary produces. node_exporter counts
seconds and bytes where pt-stalk's sources count jiffies, milliseconds,
kilobytes and sectors, so the `vm` source carries the `scale`. A quantity a
capture type cannot provide (THP, sysctl, dmesg on PMM) gets no alternative and
stays missing there, which every classifier already handles.
| `sources` | no  | Alternative recipes, tried in order when `source` yields nothing: the same quantity read from another kind of capture, such as a PMM dump. Classifiers never know which one answered. |

## The five feature types

| `type`       | value shape | example |
|--------------|-------------|---------|
| `bool`       | true / false | `os.dmesg.oom_kill` |
| `timeseries` | `[{i, t, v}]` — sample index, timestamp when the source has one, value | `mysql.status.Threads_running` |
| `numeric`    | one float | `mysql.var.innodb_buffer_pool_size` |
| `string`     | one string | `mysql.var.version` |
| `enum`       | `{enum_name, [values]}` plus the observed member(s) | `os.io_scheduler`, `mysql.processlist.states` |

### Enums

```json
"enum": {
  "name": "io_scheduler",
  "values": ["none", "noop", "mq-deadline", "deadline", "kyber", "bfq", "cfq"],
  "multi": false,
  "open": true
}
```

* `values` is the declared domain. A classifier can therefore reason about what
  the value *could* have been, not just what it was.
* `multi: true` makes it a set: every distinct member observed during the
  collection is kept. `mysql.processlist.states` is the canonical example.
* `open: true` keeps members outside the declared domain (flagged in `note`)
  instead of dropping them, because MySQL adds enum members between versions.
  A closed enum silently discards unknown members.

### Derived accessors — free on every series

Declaring a `timeseries` named `A` also provides, without any further rules:

```
A.avg  A.mean  A.min  A.min_value  A.max  A.max_value  A.first  A.last
A.sum  A.count A.median  A.stddev  A.variance  A.range  A.cv
A.delta   (last - first)
A.rate    (delta / elapsed seconds)
A.slope   (least-squares first derivative, per second)
A.d_max A.d_min   (largest single-sample jump up / down)
A.nonzero_ratio  A.zero_ratio  A.span_s  A.integral
A.pNN     (any percentile: p50, p95, p99, p99.9)
A.shards  (contiguous stretches: a gap over 5 sampling steps and 10 s splits)
A.coverage    (share of the wall-clock span actually sampled)
A.shard_hit   (share of shards where the series is non-zero at least once)
A.shard_cv    (CV of the shards' means: how much the level moves between them)
A.longest_run (longest non-zero stretch in seconds, never across a gap)
A.diff  A.per_s   (series-valued: per-sample derivative)
```

These are resolved dynamically, so `-select 'mysql.status.Queries.slope'`
works even though no rule declares it. `ashx accessors` lists them.

## Source kinds

Every kind takes `file`: a glob matched against the pt-stalk file name with its
`2026_09_10_10_16_20-` prefix stripped (`"*-iostat"`, `"iostat"`), against the
plain base name, and against the path relative to the collection root
(`"samples/mysql-status"` → `"mysql-status"`). When a glob matches several
iterations, their samples are concatenated in timestamp order and the sample
index stays monotonic.

### `kv` — flat key/value file
`key`, `sep`, `key_field`, `value_field`, `value_rest`, `section`, `require`, `skip`

`sep` is `ws` (default), `tab`, `=`, `:` or `netstat`. `netstat` handles both
shapes of `netstat -s` output (`123 label` and `Label: 123`), and `section`
scopes to an `Ip:`/`Tcp:`/`TcpExt:` block.

```json
{ "kind": "kv", "file": "*-variables", "sep": "tab", "key": "innodb_flush_method" }
```

### `ts_kv` — TS-delimited key/value snapshots → series
Same options as `kv`. pt-stalk writes `/proc/*` captures as
`TS <epoch> <date>` followed by the file contents, once per interval; each
block becomes one sample with a real timestamp.

```json
{ "kind": "ts_kv", "file": "*-meminfo", "key": "MemAvailable", "value_field": 1, "scale": 1024 }
```

### `columnar` — whitespace-aligned tables
`row_key_field`, `row_key`, `field`, `field_to`, `reduce`, `agg`, `time`,
`sample_delim`, `skip_first`, `require`, `skip`, `instanced`

* Fields are indexed **positionally**, and a negative index counts from the end
  (`-1` is the last field). This is deliberate: pt-stalk runs the customer's
  tools under the customer's locale, and `iostat`, `vmstat`, `df`, `top` and
  `mpstat` all translate their headers. The reference collection in `notek/`
  is `pl_PL` — `Średnia:`, `System plików`, `UŻYTK.`, and `1,91` for 1.91.
* `row_key` selects a row by a key field; `"*"` emits one series per key
  (device, mount point, CPU) as separate *instances* of the feature.
* `reduce` aggregates *across* fields in one row (`/proc/interrupts` spreads
  one counter over one column per CPU).
* `agg` aggregates *across* rows within one sample (`count`, `sum`, `max`,
  `min`, `avg`).
* `time` picks the sample model: `ts_line` (TS markers), `clock` (each row
  carries `HH:MM:SS`, as sysstat prints — the timestamp column is stripped
  before `field` is applied, so a 12-hour locale's `AM`/`PM` does not shift
  indexes), `delim` (a new sample starts at each `sample_delim` line),
  `row` (every matching row is its own sample), `single` (the whole file is one
  sample).
* `skip_first` drops the first sample: `iostat` and `vmstat` open with
  since-boot averages that are not part of the incident.

```json
{ "kind": "columnar", "file": "*-iostat", "time": "delim", "sample_delim": "^Device",
  "skip_first": true, "row_key_field": 0, "row_key": "*", "field": -1 }
```

### `boxtable` — repeated `mysqladmin ext` box tables → series
`key` (`"*"` for every variable). One block per iteration; multi-line values
are rejoined.

### `record` — MySQL `\G` vertical output
`block`, `where`, `agg`, `agg_field`

Files may interleave several statements' result sets; pt-stalk's
`-ps-locks-transactions` cycles four queries per interval. `block` is a regex
on the statement text, and each repeat of a statement starts a new sample.
`where` clauses use `eq`, `ne`, `re`, `nre`, `gt`, `ge`, `lt`, `le`,
`present`, `absent`.

For `type: timeseries` the aggregate is computed per snapshot; for a scalar
type it is computed over every matching row in the collection. `agg: distinct`
collects field values as strings, which is how set-valued enums are built.

```json
{ "kind": "record", "file": "*-processlist", "agg": "count",
  "where": [{ "field": "Command", "op": "nre", "value": "(?i)^(Sleep|Daemon)$" }] }
```

### `regex` — pattern over lines
`pattern`, `group`, `mode` (`first`, `count`), `true_match`, `row_key`

Every match contributes a sample, so a pattern over the four
`innodbstatus` captures yields a four-point series. `mode: "count"` returns the
number of matches. For `type: bool`, `true_match` is a regex over the matched
text; if the file exists and nothing matches, the value is a definite **false**
rather than missing. With `row_key: "*"`, capture group 1 becomes the instance
and group 2 the value.

### `section_kv` — pt-summary reports
`section` (regex on the `# Section ####` heading), `label` (`"*"` instances by
label), `pattern` + `group` to pull a piece out of a composite value.

```json
{ "kind": "section_kv", "file": "pt-summary.out", "section": "Processor",
  "label": "Processors", "pattern": "cores = (\\d+)", "group": 1 }
```

### `file_state` — presence and size
`state`: `exists`, `nonempty`, `lines` (largest single capture),
`lines_total`, `bytes`, `count` (number of matching files).

### `expr` — computed features
`expr`: an expression over other features. References are `{selector}` and may
carry an instance and an accessor:

```
{mysql.status.Queries.slope}
{os.disk.util_pct{nvme0n1}.p95}
```

Operators: `+ - * / %`, `< > <= >= == !=`, `&& || !`. Arithmetic between two
series is element-wise on the sample index, so a rule can build a derived
series and then reduce it. Referencing an instanced feature without naming an
instance pools every instance's points, which is what `max({os.disk.util_pct})`
means.

Functions: every accessor as a reducer (`avg`, `min`, `max`, `sum`, `first`,
`last`, `count`, `median`, `stddev`, `variance`, `range`, `cv`, `delta`,
`rate`, `slope`, `d_max`, `d_min`, `nonzero_ratio`, `zero_ratio`, `span_s`,
`integral`), plus `p(series, q)`, `diff(series)`, `within(series, seconds)`
(the most the series adds up to in any stretch of that length: an event count
that reads the same whether the capture is a minute or a day), `corr(a, b)`, `cov(a, b)`,
`abs`, `sqrt`, `ln`, `log10`, `pow`, `round`, `floor`, `ceil`, `sign`,
`clamp(x, lo, hi)`, `div(a, b [, fallback])`, `if(cond, a, b)`,
`coalesce(...)`, `nz(x)`, `defined(x)`. `min`/`max`/`sum`/`avg` also take
several scalars.

A reference to a feature that is missing makes the whole expression missing,
with the reason carried through — `nz()` and `coalesce()` opt out of that.
Guard divisions with `max(0.001, …)` or `div(a, b, fallback)`.

```json
{ "kind": "expr",
  "expr": "corr({os.cpu.iowait_pct}, {mysql.status.Threads_running})" }
```

When both series carry distinct timestamps, arithmetic and correlation pair
their samples by **time**. The result follows the coarser series: each of its
samples is matched with the nearest sample of the finer one, within half a
coarse step. A 1 s series against a 5 s one gives the 5 s timeline, and nothing
is invented between samples or across a gap. Series without timestamps pair by
position, and so do series whose snapshots share one, such as the two
`innodbstatus` captures of a pt-stalk iteration.

#### Short and sharded captures

A capture of a few samples, or one made of several short stretches, defeats
the algorithms that need a dozen points and reads its gaps as steps. Two
patterns still decide there (`88-short-window.json`):

* **A condition series** -- `{x} > threshold` declared as a `timeseries`
  expr -- is 0/1 per sample, and the shard accessors come free on it:
  `.longest_run` says sustained or blip, `.shard_hit` says chronic or
  episodic, `.nonzero_ratio` says how much of the time.
* **A census** pools thread-samples over snapshots (`sum(class) /
  sum(active)`): one processlist of fifty busy threads is fifty
  observations, so the profile does not need a series at all.

### `sessions` — who is doing what
`key` (one of the measures in `internal/sessions`, `sessions.Keys`), `file`
(documentation only: `*-processlist`).

The processlist, INNODB_TRX and pt-stalk's `-ps-locks-transactions`
(performance_schema `metadata_locks`, `table_handles`,
`events_transactions_current`) joined per session and per snapshot: who waits
for a metadata lock and who, at the root, holds it; which idle sessions keep a
transaction open; the oldest statement and how far it stands out; the most
common statement shape; GET_LOCK, LOCK TABLES, global read and backup locks;
the replication applier's own transactions. Replication, event-scheduler and
pt-stalk's own threads are left out of the application measures.

A measure is generic -- an age, a count, a share, whether the blocker is idle
-- so classifiers can judge it on any server. The session behind it is kept
as evidence (the thread, account, statement and where it was seen), quoted by
explanations and the summary as `who:`, never matched on by a rule.

```json
{ "kind": "sessions", "file": "*-processlist", "key": "mdl_blocker_idle_trx" }
```

### `lockdump` — InnoDB transaction and lock dumps
`file` (the capture to read, e.g. `*-log_error`), `key` (one of
`lockdump.Keys`). Reads the dumps in the file as transactions with the record
locks they hold and wait for, dated or not, and finds deadlocks as cycles in
those locks. Scalars; the transactions and statements behind each are
evidence.

### `slowlog` — an attached slow query log
`key` (one of `slowlog.Keys`), `file` (documentation only). Only an attached
slow log has one. `load`, `lock_load` and `finished` are per-minute series
with real times; the rest are scalars about the problem window. The
statements behind each are evidence.

### `queries` — the statement catalog
`key` (one of `queries.Keys`), `file` (documentation only). Reads every
statement the capture shows into one catalog, one entry per distinct
statement with its literals removed. The sources are the processlist's
`Info`, the statements InnoDB prints beside its transactions and deadlocks
(`*-innodbstatus*` and the error log), and an attached slow log. Each entry
keeps:
- what its text says (`queries.Traits`): its kind, the DDL kind and ALTER
  operations, `ALGORITHM=`/`LOCK=`, locking reads, missing WHERE, IN-list
  and offset sizes, backup and online-schema-change markers;
- how it ran: thread-samples, copies at once, longest age, thread states,
  lock waits, deadlocks, slow-log time.

Every key gives a scalar: a count, a share or an age. The keys in
`queries.Needs` need processlist snapshots and are missing without them.
The others are missing only when no statement source was captured.
`ashx queries -dir <attachment>` lists the flagged entries.
docs/quirks/ holds the MySQL and PXC manual findings behind the shapes.

```json
{ "kind": "queries", "file": "*-processlist", "key": "ddl_running_max_s" }
```

### `vm` — a PMM dump's VictoriaMetrics series
`metric`, `labels`, `instance_label`, `rate`, `agg`, `per`, `reduce`, `value_label`

| field | meaning |
|---|---|
| `metric` | The series name, e.g. `node_cpu_seconds_total`. |
| `labels` | Filters, label → regular expression (anchored): `{"mode": "iowait"}`, `{"fstype": "ext4\|xfs"}`. |
| `instance_label` | One instance per value of this label: `device`, `cpu`, `mountpoint`. |
| `rate` | Turn each counter into a per-second rate (resets skipped) before anything else. |
| `agg` | Combine the series of one instance by timestamp: `sum` (default), `avg`, `max`, `min`, `count`. |
| `per` | Divide by another `vm` source's value at the same instance and time: await = read time ÷ reads. |
| `reduce` | Collapse the instances after `per`: the fullest filesystem is a ratio per mount first, a minimum of free space second. |
| `value_label` | Read a label as the value, for info-style metrics: `mysql_version_info` → `version`. |
| `default` | As for other kinds: the value when no series matches ("no replica series" means "not a replica"). |

```json
{ "kind": "vm", "metric": "node_disk_read_time_seconds_total", "instance_label": "device",
  "rate": true, "scale": 1000,
  "per": { "kind": "vm", "metric": "node_disk_reads_completed_total", "instance_label": "device", "rate": true } }
```

A dump is read once per capture, keeping only the metrics some `vm` source
names, and only the series of the capture's MySQL service and of the node it
runs on. Every sample keeps its timestamp. PMM scrapes at several resolutions
(1 s, 5 s, 60 s) and its exporters at different instants, so `per` -- like any
expression combining two series -- pairs samples by time, not by position (see
`expr`).

## Post-processing (any kind)

| field        | meaning |
|--------------|---------|
| `scale`      | Multiply the numeric value (`1024` turns `/proc/meminfo` kB into bytes). |
| `offset`     | Added after scaling. |
| `pattern` + `group` | On a non-`regex` kind, post-filters each extracted token. |
| `true_match` | Regex deciding truth for a `bool`. |
| `true_set`   | Explicit list of true tokens; otherwise `ON`/`YES`/`1`/`true`/`enabled` and any non-zero number. |
| `default`    | Token to use when nothing matched, e.g. `"0"` for a `netstat -s` counter that is omitted while it is zero. |
| `instanced`  | `true`/`false` to override whether a glob key splits into instances. `"*"` instances by default; a narrower glob (used to absorb wording changes between tool versions) does not. |

## Missing is a value

A feature that cannot be extracted is reported with `missing: true` and a
reason, never as a zero. On the reference collection 65 of 1300 values are
missing, and every one is a correct absence: `wsrep_*` on a node whose provider
is `none`, replica status on a server that is not a replica,
`Slave_running` on 8.4 where it no longer exists, `os.io_scheduler{dm-0}`
because pt-summary printed `UNREADABLE`. Stage #4 needs that distinction to be
able to say "I'm sorry Dave"; conflating it with zero would invent evidence.
