# ASH — stages #1 to #4

Turns a support ticket's attachments -- `pt-stalk` captures, pmm-dumps and
MySQL error logs, several per ticket -- into named, typed **features**
(stage #1), then into graded **classifiers** over them (stage #2), stores both
against a **ticket** in SQLite, places an unseen collection in **cluster**
space (stage #3), and decides which past tickets — if any — are the evidence
needed to form a reply (stage #4). Beside stage #4 sits a layer of **obvious
actions**: violations of good practice and dead-clear remedies, reported
whether or not a precedent is found. The rule layers are declared in JSON —
[`features/`](features/), [`classifiers/`](classifiers/),
[`clusters/`](clusters/), [`actions/`](actions/).

The LLM step (#5) consumes what `ashx select` produces. Nothing here tries to
solve a ticket.

```
$ ./ashx extract -dir notek -select 'mysql.status.Threads_running,os.cpu.iowait_pct' -stats
FEATURE                       TYPE        VALUE                                                    UNIT
mysql.status.Threads_running  timeseries  n=60 avg=2.0167 min=2 max=3 p95=2 slope=0.001/s           threads
os.cpu.iowait_pct             timeseries  n=60 avg=0.0978 min=0 max=0.29 p95=0.22 slope=-0.0002/s   percent

$ ./ashx classify -dir notek -select 'cpu.usage,io.latency_stability,saturation.headline'
CLASSIFIER            VERDICT                       VALUE   DEGREES
cpu.usage             low, peak_low, steady         5.2543  peak_low=1.00 steady=0.89 low=0.81 idle=0.19
io.latency_stability  fluctuating, bimodal, bursty          fluctuating=1.00 bursty=1.00 bimodal=0.74
saturation.headline   insufficient_evidence                 insufficient_evidence=1.00 healthy=0.67
```

## Build and run

```sh
go build -o ashx ./cmd/ashx
go test ./...                                  # needs a collection at notek/
ASH_TEST_COLLECTION=mycase go test ./...       # or point it at your own

./ashx info    -dir notek                     # what the collection contains
./ashx list    -tags io,saturation            # what features can be extracted
./ashx describe mysql.innodb.checkpoint_age   # show a rule or a classifier
./ashx extract -dir notek -pack derived
./ashx extract -dir notek -tags galera -format json -stats -series > features.json

./ashx classifiers -tags composite            # what classifiers exist
./ashx classify -dir notek                    # the stage #2 verdicts
./ashx classify -dir notek -pack innodb -evidence
./ashx classify -dir notek -vector -format json > classified.json

./ashx store -dir notek -ticket TICKET-4711   # persist this ticket's analysis
./ashx runs                                   # what is stored
./ashx show -ticket TICKET-4711               # everything recorded about one ticket
./ashx sql "SELECT * FROM verdict LIMIT 5"    # query the history

./ashx match  -dir /new/capture -db cases.db  # where it sits in cluster space
./ashx select -dir /new/capture -db cases.db  # The Selected Tickets, or a decline
./ashx clusters                               # the cluster definitions
./ashx cluster -db cases.db                   # coverage, and proposals from history
./ashx annotate -ticket T-1 -resolution "..."  # record how a ticket was solved
./ashx eval -db cases.db -gate compare        # score clustering against labelled tickets

./ashx serve -db cases.db                     # the web interface, on localhost
./ashx mcp-server -db cases.db                # ASH as MCP tools for Claude

./ashx validate -dir notek                    # lint both layers
./ashx accessors                              # list the reducers
```

The only dependency outside the standard library is `modernc.org/sqlite`, the
pure-Go SQLite driver — no cgo, no system library, so `go build` still works
anywhere.

Packs load from `./features` and `./classifiers` when those directories exist,
otherwise from the copies embedded in the binary. Editing a rule therefore
takes effect without a rebuild; `-rules DIR` and `-classifiers DIR` point
somewhere else.

### Selecting features

```sh
-select 'os.cpu.*'                           # glob on the name
-select 'mysql.status.Queries.slope'         # a reducer, resolved dynamically
-select 'os.disk.util_pct{nvme0n1}.p95'      # one instance, one reducer
-tags saturation,anomaly                     # by tag (any match)
-pack mysql-innodb                           # by rule pack
-type enum                                   # by feature type
-all                                         # include the bulk wildcard rules
```

`-stats` adds the derived accessors to every time-series; `-series` includes
the raw points (`-format csv -series` writes one row per sample, ready for a
plot).

## The five feature types

| type | shape | example |
|------|-------|---------|
| `bool` | true / false | `os.dmesg.oom_kill`, `mysql.innodb.long_semaphore_wait` |
| `timeseries` | `[{i, t, v}]` | `mysql.status.Threads_running`, `os.disk.util_pct{nvme0n1}` |
| `numeric` | one float | `mysql.var.innodb_buffer_pool_size`, `mysql.qps` |
| `string` | one string | `mysql.var.version`, `collection.mysqld_argv` |
| `enum` | `{enum_name, [values]}` + observed member(s) | `os.io_scheduler`, `mysql.processlist.states` |

Every `timeseries` named `A` also answers to `A.avg`, `A.min_value`,
`A.max_value`, `A.p95`, `A.slope`, `A.delta`, `A.diff` and about twenty more —
resolved on demand, not declared. So the extendability the design asks for
costs nothing here: adding one series adds twenty numeric features with it.
`features/SCHEMA.md` lists them all.

Enums carry their declared domain (`{enum_name, [values]}`), so a classifier
can reason about what the value could have been. `multi: true` makes an enum
set-valued, which is how `mysql.processlist.states` reports every thread state
seen anywhere in the collection.

## What is extracted

1007 rules across 12 packs. On the reference collection in `notek/` they
produce 1300 values, of which 1235 extract and 65 are correctly absent.

| pack | features | sources |
|------|---------:|---------|
| `collection` | 15 | pt-stalk trigger and invocation, capture completeness |
| `os-cpu` | 59 | mpstat, /proc/stat, vmstat, top, ps, pmap, lsof |
| `os-memory` | 73 | /proc/meminfo, /proc/vmstat, numastat, slabinfo, /proc/interrupts |
| `os-disk` | 57 | iostat, /proc/diskstats, df, nfsiostat, dmesg |
| `os-net` | 49 | netstat -s (section-scoped), netstat -antp, pt-summary |
| `os-kernel` | 74 | sysctl, ulimit, lsblk, pt-summary system report |
| `mysql-status` | 182 | SHOW GLOBAL STATUS, as time-series |
| `mysql-variables` | 162 | SHOW GLOBAL VARIABLES |
| `mysql-innodb` | 77 | SHOW ENGINE INNODB STATUS |
| `mysql-workload` | 106 | processlist, P_S threads, metadata locks, transactions, replica status, error log |
| `mysql-inventory` | 44 | pt-mysql-summary, samples/ |
| `derived` | 109 | ratios, derivatives, correlations |

Twelve wildcard rules (`mysql.status.all`, `mysql.var.all`, `os.sysctl`,
`os.mem.meminfo`, `os.mem.procvmstat`, `os.net.netstat_s`, `os.mem.slab_objs`,
…) are tagged `bulk`: they expose *every* key in their source — around 500
status series, 1000 variables, 1000 sysctls, 300 vmstat counters, one series
per slab cache — and are skipped unless selected explicitly or with `-all`. The
exhaustive extraction is there when you want it, without drowning the default
output.

## Stage #2: classifiers

A classifier is a named **dimension** with graded **modifiers** — not a flag.
`cpu.usage` is one classifier whose modifiers are `idle / low / moderate /
high / saturated` on one axis and `steady / fluctuating / spiky / rising /
falling / step` on another, so a problem can be *high and fluctuating* at once.
Every modifier carries a membership degree in `[0,1]`, which is what stages #3
and #4 need: the fuzziness starts here rather than being invented later.

178 classifiers over 911 modifiers, in 11 packs:

| pack | classifiers | modifiers |
|------|------------:|----------:|
| `cpu` | 15 | 96 |
| `memory` | 24 | 105 |
| `io` | 18 | 122 |
| `net` | 9 | 35 |
| `mysql-workload` | 28 | 160 |
| `innodb` | 27 | 119 |
| `galera` | 13 | 58 |
| `replication` | 9 | 35 |
| `config` | 11 | 42 |
| `incident` | 11 | 63 |
| `saturation` | 13 | 76 |

A group of modifiers is produced in one of five ways, and
`classifiers/SCHEMA.md` documents each:

**`bands`** — trapezoid fuzzy sets over a scalar. Adjacent bands overlap on
purpose, so a value near a boundary reports `high=0.6 moderate=0.4` instead of
flipping.

**`algo`** — the classifications that are procedures rather than thresholds:
`shape` (Mann-Kendall τ, Theil–Sen slope, MAD outliers and a two-run split,
combined so a trend and a fluctuation damp each other), `trend`,
`variability`, `burstiness`, `duty_cycle`, `bimodality`, `changepoint`,
`imbalance` (compares the *instances* of a feature against each other),
`correlate` (ranks candidate causes by how well each tracks the metric),
`scalability` (bins throughput by concurrency quartile — throughput falling as
concurrency rises *is* saturation, whatever the utilisation says), and
`residual` (a robust regression of the metric on what should drive it, flagging
where the workload does not explain it: latency up with no more IO, threads
piling up without the throughput to account for them, the same work costing
more as the capture goes on).

**`match`** — regex over a string, enum or set feature.

**`rules` / `fuzzy`** — expressions, which may reference *other classifiers'*
memberships as `{@name.modifier}`. That is how a composite stays declarative:

```json
{ "name": "severe",
  "when": "probor(min({@io.write_latency.severe}, {@io.queue_depth.deep}), min({@io.blocked_processes.many}, {@cpu.iowait.high}))" }
```

Available operators are `min` (t-norm), `max`, `*` (product t-norm),
`probor(a,b,…)` (probabilistic sum), `fnot(x)` and `ramp(x,a,b)`.

### Everything is measured against the instance

"Too much" depends on the instance. A redo stream of 1 MB/s can saturate a
small server's log, and 300 MB/s can be routine on a large one. What decides
it is whether the log keeps up. So every metric is written relative to
something about the instance being analysed, and the bands read that ratio,
never a fixed MB/s, IO/s or count. In order of preference, a metric is
measured against:

1. **The instance's own capacity or configuration:** CPUs, RAM, the redo log's
   capacity, `max_connections`, `innodb_lock_wait_timeout`, the NIC's link speed.
2. **What the instance demonstrably does in the capture:** the throughput a
   device delivers at full busy time, the latency a device shows when quiet.
3. **The consequence:** waits, queueing (Little's law), a share of the work
   that is stalled.

```json
{ "name": "cpu.load_average", "metric": "{os.load.1m} / max(1, {os.cpu.virtual})" }
{ "name": "mysql.concurrency", "metric": "{mysql.status.Threads_running} / max(1, {os.cpu.virtual})" }
{ "name": "memory.utilization", "metric": "100 * (1 - {os.mem.available_bytes} / max(1, {os.mem.total_bytes.last}))" }
```

| area | classifiers | measured against |
|---|---|---|
| CPU-driven counts | `io.blocked_processes`, `innodb.internal_concurrency`, `innodb.io_pressure`, `innodb.read_views`, `innodb.open_transactions`, `innodb.physical_read_rate`, `mysql.query_pileup`, `saturation.profile` | CPUs (`os.cpu.scale_count`) |
| CPU-driven rates | `mysql.throughput`, `mysql.transaction_rate`, `mysql.connection_churn`, `net.client_connection_rate`, `net.throughput`, `innodb.mutex_contention`, `innodb.semaphore_contention` | CPUs, per second |
| storage throughput | `io.throughput`, `io.iops` | what the busiest device demonstrably delivers in the capture, scaled to 100% busy |
| storage latency | `io.read_latency`, `io.write_latency`, `io.flush_latency` | the device's own quiet latency (p10 of its samples), so latency above it is queueing; `io.media` reads flash or spinning from that floor |
| redo | `innodb.redo_rate`, `innodb.redo_sizing` | the redo log's capacity, plus the share of time the log's fsync path is busy (`fsync_bound`): the case where 1 MB/s is too much |
| buffer pool | `innodb.dirty_pages`, `innodb.change_buffer`, `innodb.pool_instance_balance`, `innodb.buffer_pool_pressure`, `innodb.flush_backlog` | `innodb_max_dirty_pages_pct`, the pool size, `innodb_lru_scan_depth`, page allocations, the observed flush rate |
| locks | `locking.wait_duration`, `locking.idle_in_transaction`, `innodb.lock_wait_queue`, `innodb.row_lock_contention` | `innodb_lock_wait_timeout`; waiting threads as a share of running ones |
| workload shape | `mysql.join_quality`, `mysql.sort_pressure`, `mysql.table_cache_pressure`, `mysql.connection_errors`, `mysql.metadata_churn`, `qcache.state` | the server's own selects, sorts, statements, connections, executions and inserts |
| replication, Galera | `replication.lag` (pace), `replication.parallel_apply`, `replication.binlog_volume`, `galera.apply_lag`, `galera.send_backlog`, `galera.brute_force_aborts` | the lag's slope against the source's pace, CPUs, the largest filesystem, `gcs.fc_limit`, the node's own write rate |
| memory | `memory.background_reclaim`, `memory.reclaim_pressure`, `memory.page_cache_thrash`, `memory.thp_allocation`, `memory.swap_configured` | the LRU lists, the page cache, RAM |
| network | `net.connection_states`, `net.queue_backlog`, `net.throughput` (`link`) | the configured ephemeral port range, the TCP buffer limits, the NIC's link speed |
| capacity | `io.deleted_files_held`, `innodb.redo_durability_lag` | the largest data filesystem, `innodb_log_buffer_size` |

`os.cpu.scale_count` falls back to 8 when a capture has no OS side. The per-CPU
bands were set so that an 8-CPU host keeps the old thresholds, so a MySQL-only
capture reads as before rather than going unknown. Other references don't fall
back: a classifier whose reference can't be measured reads unknown, or not
applicable when there's nothing to measure. For example, latency can't be
judged when there are almost no reads.

A few quantities stay absolute on purpose, because their consequence is the
same on any host:
- **Events whose healthy count is zero:** swap-ins, major faults, log-buffer
  waits, direct-reclaim stalls, socket errors.
- **Waits behind one blocker,** which stall whatever the host's size.
- **Time the application or the purge thread lives through:** transaction age,
  long-running queries, replication lag in seconds (next to its relative
  `pace`).
- **Per-row and per-statement properties:** rows examined, bytes sent.
- **Device queue depth:** no capture says how many requests a device serves at
  once. Nothing reads it alone: `io.saturation` counts it only alongside
  latency above the device's own floor.

Each one's documentation says why it stays absolute. A test
(`TestSizeDependentCountsAreNormalised`) fails when a classifier bands a raw
count (threads, processes, operations, waits, connections, IO/s, read views)
without normalising it or listing the reason.

### Reading status counters as time series

Most of MySQL's status variables are cumulative counters, sampled every
second or few. They are read the way time series should be.

**A counter is a rate.** A feature marked `counter` is rebuilt across
resets before any accessor sees it, so a `FLUSH STATUS` or a restart inside
the capture is not read as a huge negative rate. `.resets` counts the
restarts. Classifiers judge a counter by:
- its rate, `{x.slope}` or `{x.rate}`;
- its count over the capture, `{x.delta}`;
- its rate as a series, `{x.per_s}`, for shape, trend and periodicity.

They never use its raw value, which only says "how much since the server
started". `TestEveryStatusVariableIsClassified` requires every status variable
to reach a classifier.

**A trend is tested.** `shape` and `trend` use Mann-Kendall with ties
corrected, and with the variance inflated by the lag-1 autocorrelation of the
detrended series (Matalas / Bayley-Hammersley). Consecutive samples of a
counter are far from independent, and without the correction drift in noise
reads as a significant trend. Rising and falling need p < 0.10, with full
degree at p ≤ 0.01. The effective sample size is published with the p-value.

**A cycle is detected.** `periodicity` finds the autocorrelation peak of the
detrended series among lags that fit three times into the capture, and tests
it against the white-noise band. Examples: a checkpoint sawtooth, a cron job,
a monitoring poll.

**A counter is shown as a rate.** Wherever a value reaches a person or a
model, a counter named without an accessor appears as its reset-aware
per-second rate, never as its count since the server started:
- the web charts, tagged "rate of a counter";
- the MCP `feature_series` tool;
- `extract`, and the values `store` keeps for `show` and the ticket page;
- the "reads X = …" lines of explanations and the brief.

An explicit accessor (`.delta`, `.first`) is shown as asked.

**Samples are dated by the server's clock.** `mysqladmin ext -i1` is asked
for a sample every second, but on a struggling server one sample can take
longer, and assuming the nominal step inflates every rate exactly when it
matters. Each sample is therefore dated by the `Uptime` it reports: the
iteration's start plus the uptime elapsed. PMM samples carry their own
timestamps.

**Every status variable reaches a verdict.** Six packs, one per family, judge
the variables no classifier read before. Each takes ratios, rates, trends,
change points, cycles and lagged correlations, normalised to the instance or
to the server's own baseline:

| family | packs | examples |
|---|---|---|
| access paths, sorting, table cache | `*-status-access` | access-path mix, two-pass filesort, definition-cache thrash, a scan rate that starts mid-capture |
| statements, connections, TLS | `*-status-workload` | monitoring and ORM chatter, prepared-statement leak, DDL during the incident, kill loops |
| InnoDB transactions | `*-status-txn` | pinned read view (oldest view age in seconds), purge outpaced, bulk load, lock-wait timeouts |
| InnoDB I/O and redo | `*-status-innodb-io` | checkpoint age against InnoDB's 7/8 and 15/16 flush points, doublewrite and write amplification |
| binary log, 2PC, replication; legacy caches | `*-status-binlog-legacy` | group commit, large row events, semi-sync stalls, key cache, query cache fragmentation |
| Galera | `*-status-galera` | which node sends flow control, IST window, stuck seqno, membership churn |

**Replica lag says why.** `features/99-replication-apply.json` reads how a
replica applies what it receives:
- the apply and receive rates, in bytes of the source's binlog per second;
- the relay-log backlog;
- what each applier worker is doing in the processlist: executing, waiting
  for commit order, idle, or waiting for a lock;
- what the coordinator waits for.

Four clusters name the cause:
- **commit order** serialises the parallel applier: finished transactions wait
  for the slowest one ahead of them;
- **serial apply**: several workers configured, one at a time used;
- **local locks** block the applier;
- **a backlog that does not drain**: the replica applies exactly what arrives,
  so a lag built up earlier stays put for days.

**A correlation is tested, and can lead.** `correlate` can work on first
differences (`"on": "changes"`), which takes out shared drift. It can search
leads and lags (`"max_lag"`), because a cause moves before its effect. A
correlation votes only above the 95% chance level for its sample count.

### The server against its own history

Status counters are cumulative. The first sample of a capture therefore holds
the server's lifetime figure, and the slope holds the incident's.
`features/92-baselines.json` builds each efficiency ratio both ways, and
`mysql.baseline_shift` compares them:
- temporary tables spilled to disk;
- joins without an index;
- buffer pool misses;
- slow statements;
- failed connections;
- new threads per connection;
- full-scan rows per statement;
- load.

A ratio several times its lifetime value is new for this server: an incident.
`cluster.departed_from_baseline` asks what changed, and when. A ratio at its
lifetime value is how the server always runs: chronic, a matter of
configuration or schema.

The comparison needs counters at least a hundred times older than the capture.
That keeps the incident under 1% of the lifetime it is compared with, and a
server still warming up after a restart is not compared with its own warm-up.
Each modifier also needs enough events in the window for its share to mean
anything.

The server also keeps high-water marks:
- **`Max_used_connections`** gives `mysql.connection_high_water` and
  `cluster.connection_limit_hit_before_capture`, for an outage that ended
  before the capture began. The lifetime `Connection_errors_max_connections`
  counter supports it.
- **`memory.configured_commitment`** multiplies per-connection buffers by the
  most connections the server has held, not by `max_connections`. It adds the
  global buffers and in-memory temporary tables, as a share of RAM. Ideas for
  these came from a review of MySQLTuner's checks, re-expressed relative to
  the instance.

### Three outcomes, not two

`decided` / **`not applicable`** / **`unknown`** are kept apart. On the
reference collection 152 of 178 classifiers are decided, 26 are not applicable
(Galera on a node whose provider is `none`, replication lag on a non-replica,
per-transaction ratios on a server with no transactions) and none are unknown.
Conflating either with "healthy" would be an invented finding.

A ratio also needs a gate: `innodb.fsync_amplification` on an idle server
divides by nothing and reads "extreme", so every per-transaction ratio carries
an `applies_when` on its denominator. Modifiers of inapplicable or unknown
classifiers are omitted from the `-vector` output rather than zeroed, so a
cluster can never be matched on evidence that was never collected.

### The output stage #3 consumes

```
$ ./ashx classify -dir notek -vector
...
saturation.dominant.none_saturated          0.667
saturation.dominant.storage                 0.333
saturation.headline.insufficient_evidence   1.000
```

That last line is the hook for stage #4's ability to decline: the collection
was taken on a server that had been up four minutes, with the slow log off — and the classifier layer says so rather than reporting a healthy
server.

## Stage #2½: storage

Stage #3 compares The Selected Tickets against each other, so it needs a
history. `ashx store` runs both earlier stages and writes the result to SQLite
(`ash.db` by default):

```sh
./ashx store -dir notek -ticket TICKET-4711
./ashx store -db cases.db /captures/*/            # one ticket per directory
./ashx store -dir notek -ticket T-1 -series       # keep the raw samples too
./ashx store -dir notek -ticket T-1 -replace      # re-analyse after a rule change
```

With no `-ticket`, the ticket is the directory's own name — or its parent's
when the directory is a bare timestamp, which is how pt-stalk output is usually
filed.

### Three identities, not one

A stored run is keyed by `(ticket, collection_id, pack_id)`:

| identity | what it is | why |
|---|---|---|
| `ticket` | the label a human cares about | answers "which case was this" |
| `collection_id` | fingerprint of the captured data | re-importing the same directory is a no-op, and the same capture filed under two case numbers is detectable |
| `pack_id` | fingerprint of the rule and classifier packs | ASH's feature list is meant to grow, and extending it means re-scanning every stored ticket — `pack_id` is what tells you which runs are stale |

The packs themselves are stored too, once per fingerprint, so a run from six
months ago can still be interpreted after `features/` has moved on.

### What is stored

| table | holds |
|---|---|
| `run` | one row per analysis: ticket, host, collection time, MySQL version, pt-stalk trigger, counts |
| `feature` | every feature's value, type, unit, source file — and its `missing` flag with the reason |
| `feature_stat` | the reducers of every time-series (`avg`, `max`, `p95`, `slope`, …), so clustering never has to re-read a capture |
| `feature_member` | members of set-valued enums (processlist states, plugins, error codes) as joinable rows |
| `feature_point` | raw samples, only with `-series` |
| `classifier` | verdict, label, confidence, and the three-way outcome with its reason |
| `classifier_group` | each axis: its scalar, top modifier and human-readable evidence |
| `modifier` | **the stage #3 input** — one row per `classifier.modifier` with its degree |
| `classifier_stat` | the statistics the algorithms computed (τ, step score, correlations) |
| `action` | every obvious action as evaluated when the run was stored — fired or not, its degree, the text shown and the evidence quoted |
| `pack` | the feature, classifier and action packs, verbatim |

The `action` table is newer than schema version 2. It's created the first
time a run is stored, not when a database is opened, so an older database keeps
working and reading it never changes it. Its earlier runs report "not recorded"
(on the Tickets page and in `ashx show`) rather than "nothing fired"; re-store
them to fill it. Unlike clusters, stored actions aren't recomputed when a
ticket is read, because most of them read raw measurements the history doesn't
keep in full.

Four views do the joining: `vector`, `latest_run`, `verdict`, `run_pack`,
plus `ticket_summary` for the annotations.

### Reading one ticket back

```sh
./ashx show -ticket CASE-1001                       # metadata, clusters, classifiers
./ashx show -ticket CASE-1001 -evidence             # with the algorithms' reasoning
./ashx show -ticket CASE-1001 -all                  # including n/a and unknown classifiers
./ashx show -ticket CASE-1001 -features             # and all 1300 features
./ashx show -ticket CASE-1001 -select 'os.cpu.*,mysql.concurrency'
./ashx show -ticket CASE-1001 -format json          # or csv, one row per fact
./ashx show -run 7                                  # a specific run rather than the latest
```

Classifier verdicts come back **as they were recorded** — that is the point of
storing them. Cluster memberships are *recomputed* from the stored vector with
whatever cluster packs are loaded now, because clusters are a rule layer rather
than data; the output says so, and flags the run if the packs it was imported
with are no longer the current ones:

```
packs:  sha256:9ae0045b...  (STALE: the newest run used 3c1f90ab -- re-store to compare like with like)
```

```sh
# which tickets showed severe lock contention, strongest first
./ashx sql "SELECT ticket, degree FROM vector
             WHERE key = 'saturation.locking.severe' AND degree > 0.4
             ORDER BY degree DESC"

# co-occurrence: what else is true when locking saturation is — stage #3 in one query
./ashx sql "SELECT b.key, COUNT(*) n, ROUND(AVG(b.degree),3) d
              FROM vector a JOIN vector b ON a.run_id = b.run_id
             WHERE a.key = 'saturation.locking.severe' AND a.degree > 0.5
               AND b.degree > 0.5 AND b.key <> a.key
             GROUP BY b.key ORDER BY n DESC LIMIT 20"

# every ticket's peak concurrency
./ashx sql "SELECT r.ticket, s.value FROM feature_stat s JOIN run r ON r.id = s.run_id
             WHERE s.name = 'mysql.status.Threads_running' AND s.stat = 'max'"

# what needs re-scanning after a rule change
./ashx sql "SELECT ticket, pack_id FROM run
             WHERE pack_id <> (SELECT pack_id FROM run ORDER BY id DESC LIMIT 1)"
```

`ashx sql` with no argument prints these as a starting point. `ashx vector
-ticket T-1` reads a stored vector back.

### The invariant the storage layer enforces

**Modifiers of inapplicable or unknown classifiers are not written.** The
`classifier` row survives with its reason — knowing that Galera was checked and
found absent is worth keeping — but nothing enters the `modifier` table, so no
later stage can match a cluster on evidence nobody collected. There is a test
for exactly this.

Size, for the reference collection: about 1.3 MB per run without `-series`
(1300 features, 14 000 reducers, 1600 modifiers), 1.4 MB with, plus ~460 kB
once for the packs.

## Stage #3: clusters and matching

A cluster is a **minimal set of classifiers that forms a logical entity**.
"Storage saturated, threads piling up, CPU idle" is one shape a MySQL problem
takes; `clusters/00-core.json` names 37 of them, from `cluster.io_bound_pileup`
through `cluster.galera_flow_control` to `cluster.insufficient_evidence`.

A new collection is parsed in memory and **never stored** — it is a question,
not a record:

```sh
$ ./ashx match -dir /captures/incoming -db cases.db
new problem: /captures/incoming
corpus:      2 run(s), 2 ticket(s), 2 with a recorded resolution
cut-off:     40% membership

CLUSTER                           MEMBERSHIP  CONFIDENCE  SUPPORT  TITLE
-> cluster.row_lock_contention    87%         100%        100%     Row lock contention
-> cluster.insufficient_evidence  60%         100%        100%     Collection cannot support a conclusion
-> cluster.temp_table_pressure    50%         100%        100%     Temporary table spill
   cluster.io_bound_pileup        30%         100%        100%     IO-bound thread pile-up

precedents (2):

 1. CASE-1001  score 89%  (similarity 100%, coverage 100%)
    shares cluster.row_lock_contention: new 87%, stored 87%
    agrees on: mysql.concurrency.high, innodb.row_lock_contention.frequent, ...
    summary: Row lock pile-up on orders table
    resolution: Application retry loop held an open transaction on orders; added
                an index on (customer_id, created_at) ...
```

`match` begins with **the short version**, from the data alone (no history,
no model): the matched symptom clusters grouped by area (Replication,
Storage, Memory, CPU, Locking and so on), at most five areas, each led by its
strongest cluster with the figures its match rests on and the related
clusters beside it; then the standing risks, the urgent obvious actions
(critical and high) and what the collection cannot support:

```
in short (from the data alone):

  1. Replication: Replica lag that does not drain (76%) -- pace 1 ratio; mysql.replica.drain_eta_s = 604800; ...
     with: Replica lag: commit order serialises the parallel applier (73%)
  2. Memory: Page cache thrashing (60%) -- page cache thrash 2.96 percent of page cache per hour; ...
     with: Swapped earlier, not now (60%); Continuous background reclaim (50%)
  Risks: Unsafe durability settings (70%); Replica accepting writes (70%)
  Do first: A replica that accepts writes [high]
```

A cluster is reported under its first tag that names a resource; a layer
(innodb, workload, config) is used only when none does. The web page shows
the same summary above its tabs, as "In short", and `-format json` carries it
as `summary`. It is a list of leads, not a diagnosis.

Membership is fuzzy and many-to-many on purpose: the answer is the whole
profile — 87% of one cluster, 60% of another — not its argmax.

### Three numbers per cluster

- **membership** — how well the shape fits, via a t-norm over the members, so a
  cluster is at most as strong as its weakest required part.
- **support** — the share of member weight that could be evaluated at all.
- **confidence** — support × the confidence of the classifiers behind it. A
  cluster resting on classifiers that did not apply can score a high degree on
  thin evidence, and `-min-confidence` rejects those.

A member that was never evaluated is **not a zero**: it leaves the aggregate
and counts against support, and if it was `required` the cluster is vetoed with
a reason. Same invariant as the storage layer — no conclusion from evidence
nobody collected.

### Ranking precedents

Stored tickets are ranked by how strongly they share the matched clusters,
weighted by how **distinctive** each shared cluster is in the corpus. A cluster
every ticket belongs to cannot help choose between them — "all these hosts have
THP enabled" is true and useless — so it is discounted like a stop word
(`log((N+1)/(1+n))/log(N+1)`, floored at 0.1 because with few tickets the
frequency estimate is noisy). Overall profile similarity breaks ties, computed
as a cosine over the modifiers *both* collections decided, reported with its
coverage.

Each proposal comes with the modifiers it **agrees** and **differs** on, so it
can be checked by eye rather than trusted.

### Declining

```
No precedents proposed.
the closest cluster reached 22%, below the 40% cut-off: this problem does not
match a known shape well enough to propose precedents
```

A first-class outcome. Two curated clusters exist so it can be reached
explicitly instead of by failing to match anything: `cluster.healthy` (nothing
is wrong here; if the customer is unhappy the cause is somewhere this
collection cannot see) and `cluster.insufficient_evidence` (a
truncated window, just-restarted server, missing instrumentation — ask for a
better capture). The reference collection scores 60% on the latter.

### Discovering clusters from history

```sh
./ashx cluster -db cases.db -save clusters/discovered.json
```

Reports how well the curated clusters cover the stored history, then proposes
new ones. `-method` picks how:

- `kmedoids` (the default): k-medoids over cosine distance of the stored
  vectors, and for each group the modifiers most common inside it and least
  common outside. Medoids rather than means, so a cluster's centre is an actual
  ticket. Every run lands in exactly one group; `-k` sets how many.
- `itemsets`: closed frequent itemsets, the Apriori/FP-Growth family. Each run
  is the set of modifiers present in it (degree >= 0.5), and a cluster is a set
  that keeps turning up together -- the "minimal set of classifiers that forms
  a logical entity" read literally. The required members are the smallest set
  that picks out exactly that group of runs; the supporting ones (weight 0.5)
  were present in most of them too. Groups may overlap, so a ticket with both
  lock contention and storage saturation belongs to both shapes. No number of
  groups has to be chosen: `-k` only caps how many are proposed, ranked by
  purity (how rarely the signature appears outside the group) times coverage.
  `-min-support` is the share of runs a group needs (default 0.1, never fewer
  than two).
- `both`: the two side by side. They fail differently -- itemsets on noisy
  presence, k-medoids on overlapping shapes -- so compare them before taking a
  missing cluster to mean the shape is not in the history.

Mining needs a crisp line (`-present`, default 0.5), and a ticket just under
it would otherwise drop out of its group. Two things soften that. A supporting
member only has to be present in 80% of the group's runs (`-tolerance 0.2`);
defining members get no tolerance, because they are what the group is. And
once a cluster is built, every stored run is scored against it the way a new
problem would be: a run reaching the `-cutoff` (0.4) is admitted, and the
provenance note names each one admitted that way. A shape with a single
defining classifier is not proposed by itemsets unless `-min-members 1`;
k-medoids still shows it.

```sh
./ashx cluster -db cases.db -method itemsets -save clusters/discovered.json
```

The output is a **hypothesis**, tagged `discovered` and written with its
provenance — method, member tickets, medoid — to be read, renamed, pruned and
committed. With fewer than six stored runs it refuses rather than describing an
artefact of the sample:

```
discovery: only 2 stored run(s): clustering needs at least 6 to say anything
that is not an artefact of the sample. Import more tickets, or write the
clusters by hand in clusters/*.json
```

### Expected but missing

```sh
./ashx rules -db cases.db            # what the history says usually goes together
./ashx select -dir /new/capture -db cases.db
```

Stage #4 also mines association rules from the stored history -- "storage
saturation comes with high iowait in 95% of 40 runs" -- and reports the ones
the new problem breaks: it shows the left side, and the consequent is clearly
absent (degree 0.2 or less; undecided does not count). Either the capture
missed it, or this is not the problem those signs usually mean. It does not
change the decision; it travels with it, under "expected but missing" in
`select` and in the brief the model is given.

Rules have one or two modifiers on the left, from different classifiers than
the consequent. A pair is only tried from halves that each lean towards the
consequent without predicting it alone. A confidence threshold alone would be
noise: over hundreds of modifiers, 90% over five runs happens by coincidence
thousands of times. So every rule is tested (one-sided binomial against the
consequent's base rate) and the whole family is held to a 5% false discovery
rate (Benjamini-Hochberg); on random data it finds nothing. Below 20 stored
runs it mines nothing at all.

### Recording how a ticket was solved

A matched precedent is only useful if you can see what it turned out to be:

```sh
./ashx annotate -ticket CASE-1001 \
  -summary "Row lock pile-up on orders table" \
  -resolution "Application retry loop held an open transaction; added an index on (customer_id, created_at)."
```

Stored per ticket rather than per run, because the resolution outlives any
re-scan. `match` prints it with each proposal, or says `(none recorded)`.

### Archives and attachment bundles

Archives are `.tar.gz`, `.tgz`, `.tar.bz2`, `.tar` and `.zip`, nested to three
levels. One whose name says nothing -- an extension stripped or mangled by a
ticket system -- is recognised by its content (a zip header, or a tar inside
gzip or bzip2); a gzipped log stays a log. Zips written on Windows with
backslash paths unpack into their directories.

A ticket system's "all attachments" zip holds copies of the attachments
given beside it. Every attachment is read once: an archive unpacks to a
directory named by its content, so two copies of it are one directory, and a
loose file is matched by its content. What was set aside is said, in the
terminal and as warnings on the page:

```
ashx: note: skipped CS0042687_pmm-dump-1704784246.tar.gz: the pmm-dump is empty: all 25 VictoriaMetrics chunks have no data (...)
ashx: note: 21 attachments in prblm2/sn_customerservice_case_..._attachments are copies of attachments given beside it; each read once
```

### Loose logs: error logs, slow query logs, kernel logs

A ticket's folder often holds logs beside the captures, and ASH reads each by
its content, not its name: a file named like a log (`*.log`, `*.err`,
`*.txt`, `*slow*`, `*dmesg*`, `messages`, ...) is opened and recognised as
one of three kinds, each an attachment of its own.

- **Error logs**, of any version -- and also a log reduced to InnoDB's dumps
  alone. A deadlock pasted from `innodb_print_all_deadlocks`, or grepped out
  of a log, keeps only `TRANSACTION`, `MySQL thread id`, the statement and
  `RECORD LOCKS`, with every dated line gone. ASH reads the record locks
  themselves (`internal/lockdump`): who holds which record, who waits for it,
  and the deadlock cycles between them, over which indexes, running which
  statements (`mysql.errorlog.lock_dump.*`). Such a log is attached as
  undated, and the summary says so.
- **Slow query logs** (`internal/slowlog`, `mysql.slowlog.*`), read for time.
  Each statement is spread over the minutes it ran (a 300 s statement is five
  minutes of load, not one entry), the problem window is the stretch where
  that load stands out from the rest of the log, and the statements inside
  the window are judged against the same statements before it: one absent
  before the window and filling it is the change that came with the problem.
  Starts come from `SET timestamp` and are exact; times are shown in the
  log's own offset.
- **Kernel logs** -- `dmesg` (seconds since boot), `dmesg -T` with the
  weekday and month in the host's locale (`[Mo Apr 20 10:58:28 2026]`,
  `[pon kwi 20 ...]`), `dmesg --time-format iso`, and syslog's `kernel:`
  lines. The file is read by the same `os.dmesg.*` rules as pt-stalk's own
  kernel log, plus `os.dmesg.boot_logged`: a log that starts at a boot holds
  nothing from before it.

Clusters: `deadlock_locking_read_index_order` (copies of one SELECT ... FOR
UPDATE locking the same rows through two indexes in opposite orders),
`deadlock_gap_insert`, `slowlog_pileup_new_statement`,
`slowlog_pileup_one_statement`, `slowlog_pileup_lock_waits` and
`slowlog_scan_heavy`, each naming the statements, tables and indexes.

**The stamps.** Attachments of one ticket come from different moments, and
the summary lines them up on the host's wall clock (pt-stalk's prefixes and
`dmesg -T` are that clock; a slow log that states its offset converts to it):

```
Limit: CS0061688_mysqld.log holds no dated line: what it shows is real, but it cannot be placed in time ...
Limit: CS0061688_dmesg.txt starts at a kernel boot at 2026-04-20 10:58:28, host clock, after
       CS0061688_log-slow-queries.log (ends 09:13), CS0061688_slgrz2-laadb3 (ends 09:24): the host restarted ...
Limit: the slow queries piled up between 2026-04-20 08:19 and 09:14, host clock (...log-slow-queries.log);
       against that window: CS0061688_dmesg.txt (10:58–12:22) 104 min after it; ...slgrz1-laadb4
       (2026-05-11 09:27–2026-05-13 09:09) 21 days after it; ...slgrz2-laadb3 (09:23–09:24) 9 min after it.
       Only what was captured during it shows the incident itself
```

A problem line names the attachment its members were read from, so a slow-log
finding points at the slow log even when it was combined with a capture.

### Sessions: naming the query, the transaction, the lock holder

The counters say that something waits; only the sessions say who. ASH joins
what pt-stalk captured about each connection -- SHOW PROCESSLIST, INNODB_TRX
and `-ps-locks-transactions` (performance_schema `metadata_locks`,
`table_handles`, `events_transactions_current`) -- per session and per
snapshot (`internal/sessions`, features `mysql.session.*`), and builds
clusters on what sessions do to each other:

| cluster | what it says |
|---|---|
| `session_mdl_blocked_by_idle_transaction` | sessions wait for a table's metadata lock held by an idle session inside an open transaction |
| `session_mdl_blocked_by_long_statement` | the same, held by a statement still running |
| `session_ddl_convoy` | a DDL waits for its exclusive lock and queries queue behind it |
| `session_runaway_statement` | one statement running far longer than every other |
| `session_abandoned_transaction` | a transaction left open by a session that went idle |
| `session_query_stampede` | one statement shape (literals removed) fills the server |
| `session_flush_blocked` | FLUSH TABLES (a backup's FTWRL) waits for a long statement |
| `session_user_lock_contention` | sessions queued on a GET_LOCK name |
| `session_global_lock_blocking` | writes stopped by FLUSH TABLES WITH READ LOCK or the backup lock |
| `session_lock_tables_blocking` | LOCK TABLES serialising sessions |
| `session_replica_applier_stuck` | a replication worker holding one transaction for many minutes |

The rules are generic: every verdict is about a relationship or an age (who
blocks whom, how long a transaction stays open, how far one statement stands
out), never about how many threads there are. The root blocker comes from
`metadata_locks` when it was captured; without it ASH infers the most likely
holder and says so, at half the degree. Replication, event-scheduler and
pt-stalk's own threads are left out of the application measures, because
their `Time` is how long the thread has existed.

The session behind each verdict is the evidence, so the summary, `ashx
explain`, the web page and the model's brief name it exactly:

```
1. Replication: Replica applier stuck on one transaction (100%) -- ... 14.1 h
   who: thread 15 system user: Query for 14.1 h (Waiting for preceding transaction to commit), ...
2. Workload: One statement running far longer than the rest (100%) -- age 9.5 h
   who: thread 1227403 root@localhost: Query for 9.5 h (Killing replica) -- stop replica for channel '...'
```

### Measuring clustering against labelled tickets

Every knob in stages #3 and #4 is empirical, and without labels it is tuned by
opinion. `labels.json` (see `labels.example.json`) says, per stored ticket,
which clusters it should match (`expect`), which it clearly should not
(`reject`), which stored tickets are its real `precedents`, and whether the
right answer was to `decline`:

```sh
./ashx eval -db cases.db                       # per ticket, per cluster, totals
./ashx eval -db cases.db -gate compare         # hard against soft gate, and what changed
```

Each labelled ticket is replayed as if new, with itself left out of the corpus.
Labels are partial on purpose: a cluster nobody judged is listed as
`unjudged`, not counted as wrong — that list is what to label next. Per
cluster it reports precision, recall and, when they exist, the cut-offs that
separate the tickets that should match from those that should not.

## Stage #4: The Selected Tickets

Stage #3 says *where* a new problem sits. Stage #4 decides whether that is
enough to answer with, and on what evidence:

```sh
$ ./ashx select -dir /captures/incoming -db cases.db
new problem: /captures/incoming
corpus:      2 run(s), 2 ticket(s), 2 with a recorded resolution
operators:   min / max   cut-offs: cluster 40%, ticket 50%, coverage 60%

cluster profile (single_cluster):
  [87% of cluster.row_lock_contention, 60% of cluster.insufficient_evidence,
  50% of cluster.temp_table_pressure, 40% of cluster.thp_stall]
  below the cut-off: 30% of cluster.disk_full, 30% of cluster.io_bound_pileup

coverage of the new problem by the selected tickets: 100%
  CLUSTER                        NEW  SELECTED  ACCOUNTED  BY
  cluster.row_lock_contention    87%  87%       100%       CASE-1001
  cluster.insufficient_evidence  60%  60%       100%       CASE-1001

DECISION: ANSWERABLE WITH CAVEATS
  ! the server had been up only minutes: every rate is unrepresentative and the buffer pool is cold
  ! only 1 precedent(s) selected, fewer than the 2 a well-supported reply wants

The Selected Tickets (1):
 1. CASE-1001  relevance 100%
    accounts for 100% of the new problem; 100% of this ticket is relevant here
    shares cluster.row_lock_contention: new 87%, stored 87% (distinctiveness 0.37)
    resolution: Application retry loop held an open transaction on orders; ...
```

The profile is printed in the design's own notation. Everything here is fuzzy
set arithmetic over cluster space — the new problem and each stored ticket are
both fuzzy sets, so the tools are t-norms, t-conorms and the inclusion measures
built from them. Both operators are selectable (`-tnorm min|product|lukasiewicz`,
`-tconorm max|probor|lukasiewicz`) because which pair is right is empirical.

### Three numbers per precedent

| number | question it answers |
|---|---|
| **relevance** | How much do the two cluster profiles overlap, in *both* directions, weighted by how distinctive each shared cluster is? |
| **inclusion** | How much of the new problem does this ticket account for? |
| **reverse inclusion** | How much of what this ticket was about is relevant here? |

The asymmetry is the point. A ticket that covers the new problem *and three
other problems* has inclusion 1.0 and reverse inclusion 0.33 — it is a weaker
precedent than an exact match, and only the reverse direction says so.
Relevance is the harmonic mean of the two, which is rank-equivalent to the
weighted fuzzy Jaccard index (`J = F/(2-F)`) but reads on the same scale as the
inclusions printed beside it.

Both profiles are thresholded at the same cluster cut-off before they are
compared. That matters more than it sounds: a collection has some weak
membership in most of the 37 clusters, and on the reference collection that
sub-cut-off tail sums to more mass than the clusters that actually describe the
problem. Comparing a thresholded profile against an unthresholded one made a
collection score barely half a match against *itself*.

### The question stage #4 exists to ask

Not "which ticket is closest" but **do the selected tickets, taken together,
account for the new problem?** Cluster by cluster, the union (a t-conorm, so
two tickets each partly matching one cluster do jointly cover more of it) is
compared against the new problem's membership, weighted by how strongly the
problem belongs there.

A selection that misses the dominant cluster is not a weaker answer, it is the
wrong one — so falling below `-require-coverage` is a decline, not a caveat.
That gate is reachable independently of relevance: the distinctiveness
weighting can make a ticket look highly relevant for sharing a *rare* cluster
while the cluster the problem belongs to most strongly goes unaccounted for.

### The cut-off cascade

1. **cluster cut-off** (`-cutoff`, 0.4) — the design's figure; below it a
   cluster is not part of the problem's shape.
2. **cluster confidence** (`-min-confidence`) — rejects a high degree resting
   on classifiers that barely applied.
3. **ticket relevance** (`-ticket-cutoff`, 0.5).
4. **coverage** (`-require-coverage`, 0.6).
5. **enough precedents** (`-min-tickets`, 2) — a caveat rather than a refusal.

Every rejection keeps its reason; `-rejected` lists the tickets that were
considered and why each was passed over.

### Three outcomes

`answerable` / `answerable_with_caveats` / `declined`. Caveats are inherited
from the collection itself as well as from the selection: if
`incident.collection_quality` says the capture was taken on a
just-restarted server with the slow log off, that travels with the reply.

```
DECISION: DECLINED
  I'm sorry Dave, I'm afraid I can't do that.
  - the new problem matches 1 known shape(s), but no stored ticket reaches
    50% relevance

The analysis above is complete and worth attaching: what is missing is a
basis for a reply, not the data. This one needs Organic Intelligence.
```

That last line is the design's own point: a decline still hands over a full
analysis. What is missing is a precedent, not evidence.

## Obvious actions

Some findings need no precedent. A writable replica, an account without a
password, the general log left on, a datadir at 99%, huge pages leaving a few
gigabytes for everything else. Each one breaks a rule applied to every server,
or has one remedy nobody would argue with, or is established advice that fits
this server. `actions/*.json` declares 82 of them: fuzzy expressions over the
classifiers and cluster memberships, each with what to do, why, what it costs
(online, restart, remount) and which measurements to quote. See
[`actions/SCHEMA.md`](actions/SCHEMA.md).

They come in three kinds:

- A **violation** is true of the configuration, not an explanation of today's
  problem.
- A **remedy** is one step from evidence in the collection.
- A **rule of thumb** is published advice whose condition this server meets.
  For example, `innodb_flush_neighbors=0` on flash storage, where flash is
  established from the evidence (`io.media`), because no capture records the
  rotational flag. Each one cites its source. The 30 in
  `actions/20-rules-of-thumb.json` come from the Percona blog and Percona's
  PMM advisor documentation. A reply presents them as recommendations, never
  as faults.

Every action carries **labels** from a closed vocabulary (`innodb`,
`replication`, `storage`, `memory`, `security`, ...), so a list of them can
be filtered by area. A stronger action can supersede a weaker one, so a reply
doesn't say the same thing twice. For example, "THP is stalling the host"
supersedes "THP is on", and "the redo log is undersized" supersedes "the redo
log holds less than an hour".

Because they don't depend on the precedents, they're reported whatever stage
#4 decides. `match` and `select` print them, the web interface has a tab for
them, the brief carries them, the stage #5 instructions require every one in
the reply, and the "Sorry Dave" decline still lists them:

```
$ ./ashx solve -dir am-icnlnkt-d002 -db cases.db
decision: declined
I'm sorry Dave, I'm afraid I can't do that.
  ...
None of that stops these from being worth doing. ...
 1. [high remedy] Huge pages leave too little ordinary memory, and the host has swapped
    do:   Shrink vm.nr_hugepages and innodb_buffer_pool_size together, ...
    cost: restart, and a sysctl change
    seen: os.mem.non_huge_bytes = 7.29 GiB
    seen: os.mem.swap_used_bytes.last = 4.01 GiB
 2. [medium violation] The general query log is on
 ...
```

`ashx actions` lists the declared ones.

### Profile shape

`single_cluster`, `multi_cluster`, `diffuse` or `none`. Two strong memberships
are a **normal** outcome, not a sign the clustering is wrong — the design says
so explicitly, so `multi_cluster` carries no warning. `diffuse` (nothing above
70%, several things above the cut-off) does get one: each precedent may explain
only part of the problem.

### Tests need a real collection

The end-to-end suite runs against a pt-stalk directory, by default `notek/`.
Without one **every end-to-end test skips, and a suite that skips prints `ok`
exactly like one that passes** — so `ASH_TEST_COLLECTION` exists to point the
suite at any collection you have. Assertions pinned to specific values in the
default fixture stand aside when it is overridden, rather than failing.

The distinction matters because the bugs that have actually occurred here were
all invisible to hand-built fixtures: a weak membership tail across dozens of
clusters, a classifier gated out on an idle server, a locale that writes
`1,91` for `1.91`. At least one test has to run on real data.

### Two ways a fuzzy composite goes wrong

Both of these were found on real collections, and both are now rejected by
`ashx validate`.

**Negating one band excludes only that band.** `fnot({@cpu.usage.high})` reads
as "CPU is not high", but at 95% CPU the `high` band is zero — the value has
moved on to `saturated` — so the negation is satisfied and the composite
asserts there is no CPU saturation. 28 expressions across the packs had this
shape, which is why every `saturation.*.none` could fire alongside `severe`.
The fix is `{@cpu.usage.high+}`: that band or any worse one, as a clamped sum
over the group from that band upwards.

**A hand-written `none` enumerates the evidence twice, and the two copies
drift.** `saturation.locking` reported `none=1.00 severe=0.80` because `none`
checked row-lock contention while `severe` also read the metadata-lock queue.
`"complement": true` defines a modifier as `1 - max(its siblings)`, so it
cannot contradict them; 32 modifiers were converted. A test asserts every
complement and its strongest sibling sum to 1.

### A cluster must not fire on its preconditions

`weighted_min` has a trap: an unsatisfied member of weight `w` contributes
`1-w`, so a cluster's floor — what it scores with only its required members
satisfied — is `1 - max(supporting weight)`. A cluster whose strongest
supporting member carries 0.6 therefore scores exactly 0.40 for free, which is
the default cut-off.

That is how `cluster.thp_stall` came to match every collection from a
default-configured host: it required *THP being enabled* (true almost
everywhere) and treated the symptoms as optional. Seven of the curated clusters
had the same shape. `ashx validate` now computes each cluster's floor and
refuses any that clears 0.40 unmarked:

```
cluster.thp_stall [core]: scores 0.40 on its required members alone, at or above
the 0.40 cut-off: it will match whenever those hold, with no supporting
evidence. Raise the strongest supporting weight above 0.60, add a second
required member, or set "decisive": true if one fact really does settle it
```

`"decisive": true` is for the clusters where one fact genuinely settles it — an
OOM kill, reported page corruption. For everything else the floor is a bug.

## A ticket, end to end

```sh
# history: every past ticket's captures, archives or directories, several per ticket
./ashx store -db cases.db CS0036004_node1.tar.gz CS0036004_node2.tar.gz CS0036004_node3.tar.gz
./ashx annotate -db cases.db -ticket CS0036004 -resolution "..."

# a new ticket: analyse, select precedents, draft a reply, and record it
./ashx solve -db cases.db -tools CS0048820_db01.tar.gz CS0048820_pmm.tar.gz CS0048820_mysqld.err
```

1. **Inputs.** A ticket's attachments are of three kinds:
   - **pt-stalk captures:** a directory, or an archive (`.tar.gz`, `.tgz`,
     `.tar.bz2`, `.tar`, `.zip`); a pt-summary / pt-mysql-summary capture counts
     too;
   - **pmm-dumps,** one attachment per MySQL service in the dump;
   - **MySQL error logs,** plain or gzipped, from any server version.

   An input can be any of these, or a folder or archive holding several of
   them. Archives found in a folder are unpacked and searched in turn, as are
   archives inside archives, up to three levels deep. A ticket folder is
   usually the pile of files the customer uploaded. An archive in it that
   cannot be read (truncated, unsafe, or holding nothing ASH knows) is skipped.
   It is reported only when nothing at all was found. An error log is recognised by its content, so a log given on its own
   can have any name. Inside a folder or archive, only files named like a log
   are checked (`*.err`, `*.log`, `*error*`, `mysqld*`). The log pt-stalk
   tailed into its own capture stays part of that capture. Archives are unpacked once per
   content hash into the user cache (`-unpack-dir` moves it). Unpacking is
   defensive: no member may land outside the destination, links and devices
   are skipped, and size limits stop a decompression bomb.
2. **Ticket identifiers** come from `-ticket`, else from the name:
   `CS0036004_for-percona-collection-1.tar.gz` is `CS0036004`. They have to be
   the real ticket numbers, because the model reads precedents by them.
3. **Several attachments per ticket.** Each attachment is analysed and stored
   on its own, with its kind and the time span it observed. The attachments are
   about the same problem, but each sees a different part of it:
   - a pt-stalk capture sees the incident minutes;
   - a dump sees the hours around them;
   - an error log sees what the server said, sometimes months back.

   They are read together by kind (`cluster.Combine`):
   - Each attachment in turn is the base.
   - The classifiers the base could not decide are filled in from exactly one
     attachment of each *other* kind. Each classifier comes whole from one
     supplier.
   - A cluster takes its best such combination.

   So an error log's crash can complete a capture that measured the uptime
   after it. Two attachments of the *same* kind (two nodes, before and during)
   measured the same things, so they are never mixed: one node's CPU
   saturation and another's storage latency never combine into a shape no
   node showed. Stored tickets are read the same way.

   Nor are two attachments that name *different hosts*, whatever their kinds
   (pt-stalk's hostname file, the server's `hostname`, a dump's node): a
   ticket about a cluster brings a capture of one node and a dump of all of
   them, and node 1's swap is not completed with node 4's disks. An
   attachment that names no host, such as an error log, completes any. A
   capture that is another one again (an archive and the directory it was
   unpacked into: same kind, host and span) is read once.

   When a ticket has several attachments the brief says, under each finding,
   how strongly each one shows it on its own ("Each attachment on its own:
   db9 60%; db1 50%; db4 0%"). Which hosts have a shape and which do not is
   often the finding.

   Classifier-level similarity uses the best-matching pair of attachments.
   Every shared cluster names the attachment it is based on, and every
   explained member names the attachment it came from.
4. **A verdict needs data under it.** A classifier that read nothing the
   attachment holds is *unknown* for that attachment, not "none". This covers
   reads made directly or through the classifiers it composes. Without this
   rule, an error log would report "no CPU saturation" for a CPU it never
   measured, and spread that into every composite. For the same reason, a
   file absent from an error-log attachment is missing rather than "absent":
   there was no collection to have it.
5. **Time spans** are shown on the analysis and ticket pages, on one axis, and
   given to the model with each attachment. Some times are a wall clock whose
   zone is not stated: pt-stalk's prefixes, and 5.6-and-older error logs.
   These are kept as read and marked as such.
6. **The model's access is bounded.** With `-tools` the model gets the
   configured ticket tool (`ticket.tool` in ash.json) and nothing else
   (`-all-tools` adds the rest). That tool is wrapped so that it serves only
   the new ticket and the precedents stage #4 selected, and refuses any other
   ticket with an error that says what it may read. The brief names those
   tickets, tells the model to read each precedent before using it, and the
   instructions require every step drawn from a precedent to cite it. A
   ticket is never its own precedent.
7. **The model can ask ASH.** While it drafts the reply, the model has ASH's
   own tools, always, with or without `-tools`:
   - `ash__classifier_verdicts`: the verdicts with their degrees and
     statistics;
   - `ash__analyse_series`: a metric's analysis, never its raw samples:
     - its level;
     - a tested trend (Mann-Kendall, corrected for autocorrelation);
     - a step change with the levels before and after;
     - outliers (spikes or dips), a cycle, time above a threshold;
     - for a counter, its rate against the server's lifetime;
     - for a metric with several instances, how unevenly they are loaded;
   - `ash__evaluate`: a derived quantity in ASH's expression language,
     computed and analysed;
   - `ash__correlate`: which candidates move with a symptom, on changes, with
     the lead or lag and a test against chance;
   - `ash__explain_cluster`: why any cluster matched or did not, down to the
     windows;
   - `ash__search_rules` and `ash__describe_rule`: the rule catalogue.

   They read only this problem's attachments, in process. ASH does the
   computing: no tool returns raw samples for the model to reduce, so a trend
   is tested, not eyeballed. A question the data can answer is answered from
   the data instead of being put to the engineer, and the instructions tell
   the model to ask ASH first and to quote its figures. Each call
   shows in the web interface's trace.
8. **The reply can be short.** `brevity` sets how long it may be:
   - `normal`: as long as the model sees fit;
   - `brief`: about 250 words, the diagnosis in two or three sentences and
     then a numbered list of actions with one line of evidence each;
   - `terse`: about 120 words, one sentence and at most five bullets.

   Set it in `ash.json` as `solve.brevity`, with `ashx solve -brevity`, or
   per draft with *Length* on the Reply tab. The rules still hold at every
   length: every obvious action is listed, one line each, and every step
   from a precedent is cited. Brevity cuts the telling, not those items.
9. **The model names only rules it was given.** The brief ends with a
   glossary: every cluster and classifier it names without explaining --
   below the cut-off, shared with a precedent, agreed or differed on --
   with its meaning and, for a modifier, when it holds in the units it is
   judged in. After the draft, ASH checks every rule name in it against its
   catalogue and against what the model was shown (the brief and the tool
   results). A name ASH does not have, a modifier its classifier cannot
   produce, or a real rule the model never saw defined sends the draft back
   with the list, to be looked up and revised (at most twice). Whatever is
   still unresolved is printed under the reply, and shown above it on the
   web page, for the engineer to verify. `-no-check` skips it.
10. **The ticket becomes history.** After the reply (or the decline) is
   printed, `solve` stores the ticket's captures and records the brief, the
   decision, the precedents and the reply (`-no-store` skips this). The Tickets
   page shows them. Once `ashx annotate` records how the ticket was resolved,
   it is a precedent with a resolution for the next one.

### The ticket server

ASH reads tickets through an MCP server configured in `ash.json`. The server
is either a local command (stdio) or a URL (streamable HTTP).

**OAuth login (ServiceNow's MCP servers).** These want an OAuth bearer
token on every request -- a request without one gets HTTP 401
`{"error":"Authorization header not found"}`, whatever other key it carries --
and they offer only a person's login (authorisation code with PKCE S256) and
its renewal (refresh token). An administrator registers an OAuth client for
ASH on the instance (there is no dynamic registration), with the exact
redirect URI ASH will use. Every credential and endpoint has a place in
`ash.json`:

```json
{
  "mcpServers": {
    "tickets": {
      "url": "https://<instance>.service-now.com/sncapps/mcp-server/mcp/<server>",
      "auth": {
        "type": "oauth",
        "client_id": "<client ID from the administrator>",
        "token_auth_method": "none",
        "redirect_uri": "http://localhost:8765/callback",
        "auth_url": "https://<instance>.service-now.com/oauth_auth.do",
        "token_url": "https://<instance>.service-now.com/oauth_token.do",
        "revocation_url": "https://<instance>.service-now.com/oauth_revoke.do"
      }
    }
  }
}
```

| field | what it is |
|---|---|
| `client_id` | the client the administrator registered |
| `client_secret` / `client_secret_env` | a confidential client's secret, in the file or in an environment variable; a public client (a tool on a laptop) has none and relies on PKCE |
| `token_auth_method` | `none` (public), `client_secret_basic` (HTTP Basic) or `client_secret_post` (in the form); empty picks `none` without a secret, else whichever the server accepts |
| `redirect_uri` | must match the registered URI exactly (`localhost` and `127.0.0.1` differ). A loopback URI is listened on -- `localhost` on both IPv4 and IPv6; any other is a hosted callback, and the address the browser lands on is pasted back. Default `http://localhost:8765/callback`, or that port from `redirect_port` |
| `auth_url`, `token_url`, `revocation_url` | the endpoints; empty ones are discovered from the server's metadata (RFC 9728, RFC 8414) |
| `scopes` | sent only when set; ServiceNow advertises none, so leave it out unless the administrator says otherwise |
| `resource` | the RFC 8707 resource parameter; empty sends the server URL, `"-"` sends none |

Then log in once. You can do it from the terminal with `ashx mcp login`, or
from the web interface: *Ticket server: log in* in the header, or the panel
on the Reply tab. Either way:
- the ServiceNow login page opens in the browser, with PKCE S256;
- the redirect comes back to the `redirect_uri` -- ASH's own listener, or,
  for a hosted callback, the address you paste back;
- the tokens are stored in `~/.config/ash/tokens/`, readable only by you;
- from then on ASH renews the access token by itself, storing a rotated
  refresh token, and retries once when the server refuses a token.

A redirect URI that is the web interface's own address -- `localhost` on the
port `ashx serve` listens on, e.g. `http://localhost:8347/callback` -- is
taken by the interface itself: log in from its *Ticket server* panel, and the
browser's return trip finishes the login there. `ashx mcp login` cannot
listen on that port while the interface runs, and says so.

`ashx mcp logout` revokes the refresh token at the revocation endpoint and
forgets the tokens. The web login is offered only on loopback: the redirect
comes back to the machine the browser runs on. Tool names come from the
server's `tools/list` after the login (`ashx mcp` lists them); set
`ticket.tool` from that list.

**API key in a header.** A URL server that wants an API key gets it as a
header on every request:

```json
{
  "mcpServers": {
    "tickets": {
      "url": "https://tickets.example.com/mcp",
      "headers": {"x-sn-apikey": "<api key>"}
    }
  },
  "ticket": {"tool": "tickets.get_ticket", "arg": "ticket_id"}
}
```

`ash.json` holds the key, and it is kept out of git; `headers_env` takes a
header's value from an environment variable instead (`{"x-sn-apikey":
"SN_API_KEY"}`). `ashx mcp` lists the configured servers and their tools,
which is the quick way to check that the key is accepted.

### Error logs, by version

The parser (`internal/parse/errorlog.go`) reads every format the server has
written:

```
8.0+     2026-07-17T09:49:46.581439Z 0 [Warning] [MY-010068] [Server] CA certificate ca.pem is self signed.
5.7      2019-01-01T12:00:00.123456Z 0 [Note] InnoDB: Buffer pool(s) load completed
5.6      2014-03-04 12:10:31 12345 [Note] InnoDB: Completed initialization
         2014-03-04 12:10:31 7f7d0e1bd700 InnoDB: Error: ...
5.5      140304 12:10:31 [Note] Plugin 'FEDERATED' is disabled.
         140304  2:10:31  InnoDB: Initializing buffer pool
MariaDB  2019-01-01 12:00:00 0 [Note] ...
```

- 8.0 puts an error code and a subsystem in brackets. 5.x has neither, and
  prefixes the message instead (`InnoDB:`, `WSREP:`). The
  `mysql.errorlog.subsystems` rule reads both.
- Lines without a timestamp belong to the entry above them: stack traces,
  monitor dumps.
- An explanation quotes the lines a log feature matched, each with the time
  of its entry:

```
mysql.errorlog.has_crash matched mysqld.err:10 (2026-09-11 13:52:00Z): 13:52:00 UTC - mysqld got signal 6 ;
```

## Why a cluster was selected

Every matched cluster can be explained down to the data, and for a time
series, down to the moment:

*cluster* → *each member* (its degree, weight and role, and the term it
contributed) → *the classifier's value* (and how the series was reduced to
it) against its bands → *the series* → *the stretches where the condition
held*.

```sh
./ashx explain abcd                                    # every cluster above the cut-off
./ashx explain -select cluster.device_pegged abcd      # or one, matched or not
./ashx explain -format json abcd
```

```
cluster.device_pegged -- Storage device at its limit: 73%
  required  io.utilization is pegged | busy: μ 1.00 (must reach 0.05)
      level = 100 percent (max of the series)
      pegged (rises 85 → 98): μ 1.00, held in 100% of samples: sample 0–sample 57, peak 100
  supports  io.queue_depth is very_deep: μ 0.55, w 0.60, caps the score at 0.73 -- this set the score
      max: 84.89 at sample 41
      very_deep (rises 32 → 128): μ 0.55, held in 2% of samples: sample 41, peak 84.89
```

- **Windows come from the bands themselves.** Each band's membership function
  is applied to every sample. A stretch where it reaches 0.5 or more is a
  window, with its peak. The windows are computed at full resolution. For a
  duty cycle, the windows are the samples above its threshold.
- **Marks.** A value read by `max` or `min` is marked at the sample it was
  read from. A `shape` group that found a step is marked where the level
  changed.
- **Composites** (rules and fuzzy groups) list the classifiers they are built
  from and the feature values their expressions read.
- **The member that set the score.** Under `weighted_min`, this is the member
  with the lowest term below 1. When every member held fully, no member is
  marked.
- **Stored with the ticket.** `store` and `solve` record each decided
  classifier's evidence with the run, in a table created on first write.
  Series are thinned to 600 points by keeping each bucket's lowest and
  highest sample, so spikes survive. A stored ticket can be explained after
  its capture is gone. Tickets stored before this feature have no evidence
  until they are stored again. Their memberships are still shown.
- **In the web interface,** an expanded cluster on the analysis or ticket
  page has *Show the evidence*. One card per member gives its plot:
  - the series;
  - shaded stretches where the member held;
  - dashed band edges and the value judged;
  - dots at the decisive samples.

  Band edges far from the data are listed instead of being drawn, so a series
  around 12 is not flattened by an edge at 500.
- **In the brief,** each finding has a "Why, from the data" list: members
  that did not count are left out, and so are verdicts that scored zero. The
  system prompt tells the model to cite those values and windows and no
  others.

## PMM dumps

A ticket may come with a `pmm-dump` instead of, or as well as, a pt-stalk
capture: VictoriaMetrics series exported from PMM for a host and a time range.
ASH reads it as another kind of capture, and nothing above the feature layer
changes:

```sh
./ashx match -db cases.db pmm-dump-1784786718.tar.gz
./ashx solve -db cases.db CS0012345_pmm.tar.gz CS0012345_node1.tar.gz   # mixed is fine
```

- **One capture per MySQL service.** Each MySQL service in the dump is a
  capture, read with the node_exporter series of the node it runs on. A dump
  of a three-node cluster is one ticket with three captures, exactly like
  three pt-stalk directories. Other services (PostgreSQL, MongoDB) are not
  analysed. A dump with no MySQL data says so, including the common case of
  an export whose filter matched nothing.
- **Features have several sources.** Each feature keeps its pt-stalk recipe
  and gains a `vm` alternative (see `features/SCHEMA.md`):
  - every numeric `SHOW GLOBAL STATUS` and `VARIABLES` feature, including the
    exporter's labelled families (`Com_*`, `Handler_*`, `Innodb_rows_*`, the
    buffer-pool pages);
  - meminfo and `/proc/vmstat`;
  - CPU by mode, load, the scheduler, per-device disk latency, utilisation and
    queue, filesystems, TCP counters, replication status, the version.

  What PMM does not export -- the InnoDB status text, the error log, dmesg,
  sysctl, THP, per-process CPU -- stays missing, and the classifiers that need
  it say unknown.
- **Mixed resolutions.** PMM scrapes at 1 s, 5 s and 60 s, and its exporters
  at different instants. Every sample keeps its timestamp, rates divide by
  real time, and arithmetic between two series pairs samples by time, not by
  position. pt-stalk results are unchanged by this.

Not yet: QAN data (the ClickHouse part of a dump), and picking a time window
out of a dump that covers days. Today the whole range is analysed, which
dilutes a short incident in long averages.

## PMM dumps

A ticket may come with a `pmm-dump` instead of a pt-stalk capture, or as well
as one: VictoriaMetrics series exported from PMM for a host and a time range.
ASH reads it as another kind of capture, and nothing above the feature layer
changes:

```sh
./ashx match -db cases.db pmm-dump-1784786718.tar.gz
./ashx solve -db cases.db CS0012345_pmm.tar.gz CS0012345_node1.tar.gz   # mixing kinds is fine
```

- **One capture per MySQL service.** Each MySQL service in the dump is a
  capture, read together with the node_exporter series of the node it runs on.
  A dump of a three-node cluster is one ticket with three captures, exactly
  like three pt-stalk directories. Other services (PostgreSQL, MongoDB) are not
  analysed. A dump with no MySQL data says so, including the common case of an
  export whose filter matched nothing.
- **Features have several sources.** Each feature keeps its pt-stalk recipe and
  gains a `vm` alternative (see `features/SCHEMA.md`):
  - every numeric `SHOW GLOBAL STATUS` and `VARIABLES` feature, including the
    exporter's labelled families (`Com_*`, `Handler_*`, `Innodb_rows_*`, the
    buffer-pool pages);
  - meminfo and `/proc/vmstat`;
  - CPU by mode, load and the scheduler;
  - per-device disk latency, utilisation and queue;
  - filesystems, TCP counters, replication status and the version.

  What PMM doesn't export -- the InnoDB status text, the error log, dmesg,
  sysctl, THP, per-process CPU -- stays missing, and the classifiers that need
  it read unknown.
- **Mixed resolutions.** PMM scrapes at 1 s, 5 s and 60 s, and its exporters
  at different instants. Every sample keeps its timestamp, rates divide by real
  time, and arithmetic between two series pairs samples by time, not by
  position. pt-stalk results don't change.

Not done yet:

- **QAN data,** the ClickHouse part of a dump.
- **Choosing a time window** from a dump that covers days. Today the whole range
  is analysed, which dilutes a short incident in long averages.

## The web interface

```sh
./ashx serve -db cases.db                     # http://127.0.0.1:8347/
./ashx serve -db cases.db -listen 127.0.0.1:9000 -dir /captures/CS0012345
```

The same five stages behind a browser, for one engineer on their own machine.
It calls the functions the CLI calls and adds no logic of its own, so a figure
on the page is the figure `ashx select` prints.

**Analyse** takes a ticket's attachments, one path per line: pt-stalk
directories or archives, pmm-dumps, MySQL error logs, or a folder or archive
holding several. Type them, or pick them with *Browse…*. The browser marks
the folders that are an attachment and lists archives and error logs. *Add*
appends a path to the list, and *Analyse* replaces the list with it. With
several attachments, or one that is not pt-stalk, the page lists them with
their time spans on one axis. It then shows "In short" -- the matched
clusters grouped by area with the figures behind each, the risks, what to do
first and the collection's limits (see stage #3) -- and:

| tab | stage | what it is |
|---|---|---|
| Clusters | #3 | symptom clusters against the cut-off, standing facts kept apart, each one opening to its member scores |
| Selected tickets | #4 | the decision and its reasons, coverage per cluster, The Selected Tickets, and the ones considered and rejected |
| Classifiers | #2 | every verdict with its degrees, evidence and statistics; a feature it reads opens as a chart of the captured series |
| Reply | #5 | the ticket text and question, *Preview the brief* (`solve -show-prompt`), and *Draft reply* |

Stages #1 to #3 take seconds per collection, so their result is kept in memory
(the last six inputs). Moving a cut-off or changing a t-norm re-runs only
stage #4 and is immediate; *Re-read* reads the attachments and the rule packs
again, which is what to press after editing a rule. Nothing is written to the
history database: a new problem is a question, not a record.

*Draft reply* streams what is happening -- MCP connections, the ticket fetch,
each tool call -- and ends in exactly one of a reply, ASH's own decline, the
model's refusal, or an error. When stage #4 declined, no model is called unless
*Ask anyway* is ticked, exactly as `solve -anyway`. MCP servers are started
only when the request needs them: pasting the ticket text and leaving tools off
needs none.

**Tickets** lists the history by what each ticket is. Every ticket gets
plain *traits*, read off the classifier verdicts it stored (a degree of 0.5 or
more; `cmd/ashx/traits.go`):

| group | traits |
|---|---|
| product | PXC, Percona Server, MySQL, MariaDB |
| topology | replica, replica behind, large / small instance |
| bottleneck | CPU-, IO-, memory-, lock-, connection-bound, not saturated |
| storage | slow storage, fast storage, network storage |
| queries | slow queries, query pile-up |
| state | healthy, incident, thin data |

Above the list, each trait shows how many tickets have it; clicking one
filters the list to those tickets, several to the tickets with all of them,
and a search box matches the ticket, host, problems and resolution. A row
gives the ticket and host, when it was collected, the MySQL version, its
traits, its strongest problems (symptom clusters above the cut-off) and
whether a resolution is recorded; the headers sort. The *Cluster matrix*
switch adds the heat map of every listed ticket against every cluster.

Picking a ticket shows its metadata, summary and resolution, and its cluster
memberships with the member scores behind them, as `ashx show` does.
Memberships are recomputed from the stored vector with the cluster packs
loaded now, and a ticket stored with older packs is marked *stale*.

**+ Add a ticket** stores a ticket from the page, as `ashx store` does: a
ticket ID (or none, to take it from the file names), the attachments one per
line or picked with *Browse…* -- a ticket folder or archive is searched --
and optionally a summary and the resolution, which make the ticket a
precedent with an answer. It is offered only when the interface is on
loopback.

*Remove…* on a row, or *Remove from history…* on a ticket's page, deletes the
ticket after asking: its stored runs and everything they hold, the replies
drafted for it, and its summary and resolution, in one transaction. It
cannot be undone short of storing the ticket again, and it too is offered
only on loopback.

**Rule catalogue** is `list`, `classifiers`, `clusters` and `describe` with the
cross-references followed: which classifiers read a feature, which features and
classifiers a classifier reads, which clusters name it.

The frontend is three files in `cmd/ashx/web/`, embedded in the binary: no
framework, no build step, no dependency.

### Who can reach it

The listener is bound to loopback. That is still reachable from any page open
in the same browser, and this server reads directories by path and can spend
API credit, so requests carrying another site's `Origin`, a `Host` that is not
loopback, or a POST body that is not `application/json` are refused.

There is no authentication. `-listen 0.0.0.0:8347` works and prints a warning,
and it means anyone who can reach the port can browse this machine's
directories and use the configured API keys. Do not do that on a shared
network; a team deployment needs login and upload instead of local paths, and
is a different piece of work.

## Using ASH from Claude

`ashx mcp-server` runs ASH as an MCP server on stdio. Claude Code, Claude
Desktop or any other MCP host can then analyse a collection with Percona's
rule packs, and the model on the host does stage #5 itself. No API key is
needed on the ASH side, because nothing in it calls a model.

```
claude mcp add ash -- /path/to/ashx mcp-server -db /path/to/cases.db
```

For Claude Desktop, add the same command to `claude_desktop_config.json`:

```json
{"mcpServers": {"ash": {"command": "/path/to/ashx", "args": ["mcp-server", "-db", "/path/to/cases.db"]}}}
```

Use absolute paths. The host starts the server in a directory of its choosing,
and relative paths for `-db` and for collections resolve against that
directory. Rule packs come from `./features`, `./classifiers`, `./clusters`
and `./actions` there if present, else from the binary. `-rules`,
`-classifiers`, `-clusters` and `-actions` pin them.

The server offers six read-only tools and one prompt:

| | |
|---|---|
| `analyse_collection` | stages #1–#4 for a ticket's attachments (`dir`, or several in `inputs`); returns the brief `ashx solve -show-prompt` would send, headed by the stage #4 decision |
| `classifier_verdicts` | stage #2 labels and degrees, filtered by name |
| `feature_series` | a feature selector's values, statistics and thinned series |
| `search_rules`, `describe_rule` | the rule catalogue |
| `find_collections` | what under a path is an attachment: pt-stalk captures and pmm-dumps, archives, MySQL error logs |
| prompt `diagnose` | ASH's stage #5 instructions, pointed at a directory (`/mcp__ash__diagnose` in Claude Code) |

The decline still applies when the call comes from the other direction. When
stage #4 declines, the first line of `analyse_collection`'s result says so and
tells the model not to diagnose anyway, and the server's instructions say the
same. `analyse_collection` returns its brief as text only. A host given
structured content as well may show the model that instead, and a summary of
the evidence is not the evidence.

`ashx serve` offers the same tools over streamable HTTP at `/mcp`, with the
same loopback and origin guard. Its analyses share the web page's cache.

## Design notes

**The host is read from `/proc` first, and across the boundary second.**
`iostat` and `mpstat` exist only where sysstat is installed, and `dmesg` only
where pt-stalk ran with privilege; the `/proc` captures (`procstat`,
`diskstats`, `interrupts`, `meminfo`, `procvmstat`, `netstat_s`) are in every
collection. `features/15-os-proc.json` rebuilds CPU shares, per-CPU idle and
softirq (USER_HZ is fixed at 100, so a per-CPU jiffy rate *is* a percentage),
block-device latency and utilisation, NIC-queue and IPI rates from them, and
the CPU and I/O classifiers `coalesce()` the sysstat view with the `/proc` one.
Then `classifiers/14-host.json` asks the questions neither side answers alone:
whether the block layer carries the database's I/O at all (InnoDB bytes against
block bytes; network receive against InnoDB reads), what read and fsync latency
InnoDB itself experiences (Little's law over the pending counts, which works on
NFS where nothing on the host does), how much RAM static huge pages leave for
everything else, and whether memory pressure is in the window or only in the
since-boot counters. When the database's storage is invisible to the block
layer, `io.saturation` does not apply and block-device clusters are excluded,
so an idle local disk can no longer stand in for the database's storage.
`am-icnlnkt-d002` — NFSv3 datadir, 88% of RAM in huge pages, no sysstat — and
`abcd` — local NVMe — pin it in `internal/cluster/host_test.go`.

**Positional column indexes, on purpose.** `pt-stalk` runs whatever tools the
customer's host has, under the customer's locale. The reference collection was
taken on a `pl_PL` machine: `iostat` prints `1,91` for 1.91, `df`'s header is
`System plików ... zamont. na`, `top` says `UŻYTK.` and `mpstat`'s average
block is `Średnia:`. Rules therefore address columns by index — negative
indexes count from the right, which is what makes the `df` rules work at all —
and all number parsing goes through `internal/parse.Number`, which accepts
comma decimals, grouped thousands, `kB`/`MiB`/`1,8T` suffixes and `0:01.77`
clock durations. `internal/parse/num_test.go` pins that behaviour.

**Counters stay counters.** `mysql.status.Queries` is the raw cumulative value,
as captured. Its per-second rate is `mysql.status.Queries.slope` — a
least-squares fit over the whole window — or `.diff` for the per-sample series.
Storing rates instead would throw away the shape, and the shape is the evidence.

**Samples are indexed, and timestamped where possible.** `/proc` captures carry
pt-stalk's `TS <epoch>` markers, so those series have real times; `mpstat` rows
carry a wall clock; `iostat` and `vmstat` carry neither, so their samples are
positional. Reducers use timestamps when they exist and the collection interval
otherwise, and correlations align two series on the sample index. Both
iterations in a directory are concatenated into one series with a monotonic
index.

**Missing is a value, never zero.** Every unextractable feature reports
`missing` plus a reason. On `notek/` the 65 absences are all real: `wsrep_*` on
a node whose provider is `none`, replica status on a server that is not a
replica, `Slave_running` on 8.4 where the variable no longer exists,
`os.io_scheduler{dm-0}` because pt-summary printed `UNREADABLE`. Stage #4 needs
that distinction to be able to say "I'm sorry Dave"; folding absence into zero
would manufacture evidence.

**Expressions are the knowledge layer.** The `derived` pack is 109 rules that
are each one line of arithmetic over other features:

```json
{ "name": "mysql.innodb.bp_miss_ratio", "type": "numeric",
  "source": { "kind": "expr",
    "expr": "{mysql.status.Innodb_buffer_pool_reads.slope} / max(0.001, {mysql.status.Innodb_buffer_pool_read_requests.slope})" } }

{ "name": "ash.corr_iowait_threads_running", "type": "numeric",
  "source": { "kind": "expr",
    "expr": "corr({os.cpu.iowait_pct}, {mysql.status.Threads_running})" } }
```

That is where "derivatives, ratios, correlations, anomalies, averages" from the
design document live. Adding a piece of condensed knowledge means adding a line
of JSON, and `ashx validate` will tell you if it references a feature that does
not exist.

## Extending

Add a rule to the right pack in `features/`, or a classifier to one in
`classifiers/`, then:

```sh
./ashx validate -dir notek
./ashx extract  -dir notek -select 'your.new.feature' -stats
./ashx classify -dir notek -select 'your.new.classifier' -evidence
./ashx match    -dir notek -db cases.db
./ashx select   -dir notek -db cases.db -rejected
```

`ashx validate` lints all four layers: unknown source kinds, uncompilable
regexes (including Perl syntax RE2 does not support), expressions naming
features or classifiers that do not exist, algorithms given modifiers they do
not produce, bands that are not monotonic, and clusters naming modifiers no
classifier can produce.

Read `features/SCHEMA.md` for the nine source kinds,
`classifiers/SCHEMA.md` for the five group types and ten algorithms, and
`clusters/SCHEMA.md` for the aggregates and the matching arithmetic, and
`actions/SCHEMA.md` for obvious actions. If a new
source needs a shape none of them can express, add a kind in
`internal/extract/kinds.go` and register it in `internal/extract/validate.go`;
a new algorithm goes in `internal/classify/algo.go` and its modifier list in
`internal/classify/validate.go`.

## Layout

```
features/            stage #1 rules: 16 JSON packs + SCHEMA.md
classifiers/         stage #2 classifiers: 14 JSON packs + SCHEMA.md
clusters/            stage #3 clusters: 4 curated packs + SCHEMA.md
actions/             obvious actions: 2 JSON packs + SCHEMA.md
cmd/ashx/            CLI
cmd/ashx/web/        the web interface: index.html, app.js, style.css (embedded)
cmd/ashx/mcpserver.go  ASH as an MCP server (ashx mcp-server, and /mcp)
internal/feature/    the five feature types, the rule schema, the registry
internal/parse/      locale-tolerant scanners: numbers, TS blocks, box tables,
                     \G records, pt-summary sections
internal/extract/    the collection index and the nine extractor kinds
internal/derive/     series statistics, the accessors, the expression language
internal/classify/   the classifier model, the ten algorithms, the evaluator
internal/store/      the SQLite schema and the run/feature/classifier writer
internal/cluster/    cluster membership; k-medoids and itemset discovery
internal/expect/     association rules from history; expected-but-missing checks
internal/selection/  stage #4: fuzzy set selection, coverage, the decision
internal/action/     obvious actions: evaluation, supersession, validation
notek/               reference pt-stalk collection used by the tests
```

## Next steps

1. **Make the gating saner.** Clusters are gated: required members must
   reach a floor, supporting members can only lower the score through
   `weighted_min`, and members that could not be judged are skipped. Review
   the gating so a cluster's score means the same thing across clusters:
   - members must hold at the same time in the capture, using the windows the
     explanations compute;
   - supporting evidence adds up instead of only capping the score;
   - members that could not be judged count against support instead of being
     ignored;
   - overlapping clusters are ranked against each other, so the more specific
     one wins.
2. **Real PMM data.** Verify the `vm` mappings against a pmm-dump that holds a
   MySQL service; the samples here hold none.
3. **A time window for long captures.** `-from` and `-to`, or the window
   around the incident, so that a dump covering days is not averaged flat.
4. **QAN.** Read the ClickHouse part of a pmm-dump: query-level evidence for
   the slow-query and locking clusters.
5. **Resolutions from the ticket system.** `ashx annotate -fetch` pulls closed
   tickets' resolutions through the ticket tool, so precedents can say what
   worked.
6. **Measure accuracy.** Replay resolved tickets with each held out, and turn
   the cut-offs from judgement into measurement.

## Cases: stage #5 worked by agents

`ashx solve` asks one model for one reply. A **case** works the same ticket
the way an engineer does. Stages #1 to #4 run exactly as before, and then
several agents take turns:

```sh
./ashx serve -db cases.db                         # Cases tab: new case, live view, chat, draft
./ashx investigate -db cases.db -ticket CS0048820 CS0048820_db01.tar.gz CS0048820_mysqld.err
```

* **Planner.** Reads the brief and the case state. It forms *hypotheses*
  grounded in the clusters, verdicts, obvious actions and precedents. For
  each one it assigns *intents*: bounded checks with a stated confirm or
  refute condition. It wakes whenever the case graph changes, and each wake
  is a fresh session. A todo list kept in the case carries a dependent
  sequence of checks across wakes, so the planner assigns one step at a time.
  When the hypotheses are settled, or can't be settled with the data at
  hand, it concludes.
* **Workers** (`agents.workers`, default 3). Each carries out one intent with
  ASH's own tools (`analyse_series`, `evaluate`, `correlate`, verdicts,
  cluster explanations, the catalogue) and records **facts** with their
  evidence, plus **findings** that confirm, refute or leave a hypothesis
  open. When the deciding evidence is not in the attachments, a worker
  proposes a **data request** saying exactly what to collect and how.
  Workers can search each other's traces before repeating work.
* **The question comes first.** The shapes stage #3 matched are ranked by
  how strongly they hold, and the strongest shape on a server is often not
  what the customer asked about. The brief therefore opens with *On what the
  customer raised*: the clusters and classifier readings whose own
  descriptions share the customer's words (`internal/relevance`: the rules'
  names, titles, tags and docs as the vocabulary, a word weighing as much as
  it is rare among them and once per time the customer uses it; no
  hand-written topic list). It lists the shapes that were evaluated and do
  *not* hold too, since "no" answers a question. Hypotheses are seeded from
  those shapes first, at any strength above the cut-off, then from the
  strongest others. A long ticket that touches many rules a little is about
  none in particular, and gets no such section.
* **Reporter.** Drafts the customer reply from the brief and the
  investigation, under the same instructions and the same rule-name check as
  `solve`. Open data requests become the "what we need from you" part.
* **Assistant.** The case's chat. You ask it questions, and it can turn your
  direction into a **hint** that outranks the planner's own plan, assign a
  check, restart the investigation, or have the draft rewritten.

A stage #4 decline still stops the case before any model is called. *Investigate
anyway* overrides it, and the draft then rests only on what the agents
measured. ASH **never posts**: the draft is for the engineer to review and
send.

Everything is a graph per case (goal → hypothesis → intent → fact /
finding, plus hints, data requests and drafts). Every model turn and tool
call is kept as activity. Both live in a separate SQLite file
(`-cases`, `agents.cases_db`, default `ash-cases.db`). The page follows a case
live over server-sent events. A case left mid-run by a restart is marked
stopped and resumes from where it was.

### The approval gate

MCP tools reach the agents through a gate. ASH's own tools (`ash__`,
`skill__`, `case__`) are never gated; MCP servers may not use those names.

| policy | applies to, unless `agents.approval` says otherwise |
|---|---|
| allow | the ticket tool, already restricted to this case's ticket and its precedents |
| deny  | MCP tools whose names read like writes: create, update, comment, work_note, close, resolve, assign, send, delete… |
| ask   | every other MCP tool: the call waits in the case view (*Allow once*, *Allow for this case*, *Deny*) and is denied after `approval_timeout_seconds` |

`agents.approval` maps globs on `<server>__<tool>` to a policy, and the most
specific match wins. **Settings → MCP servers → Test** lists every tool with the
policy it would get.

### Skills

A skill is a folder with a `SKILL.md`, the format used by Claude Code and the
Agent Skills repositories. Its front matter gives a `name` and a one-line
`description` of when it applies. Agents see every enabled skill's
description and load the body (`skill__load`) and its reference files
(`skill__read_file`) only when a case calls for one. Skills are Percona's
know-how about gathering and reading data. They are guidance, not evidence,
and ASH runs none of their scripts.

```sh
./ashx skills install percona/support-skills/mysql@main   # owner/repo[/path][@ref] or a github.com URL
./ashx skills install https://github.com/anthropics/skills/tree/main/skills/pdf
./ashx skills list
./ashx skills disable some-skill
./ashx skills new galera-sst-triage -summary "Diagnose a PXC node that fails to join through SST"
```

Skills are looked up in `skills.dirs` (default `./skills`, then
`~/.config/ash/skills`), and installs go to the first. A private repository
needs `GITHUB_TOKEN`. An install unpacks defensively: no links, nothing
outside the folder, size limits. Nothing is written unless every `SKILL.md`
in the archive parses.

### Settings in the browser

Everything `ash.json` holds can be set up in **Settings**, starting from no
file at all. The sections:

* **Models.** Kind, model, endpoint, effort, thinking, temperature, token
  cap, gateway headers and the API key. Also:
  * **Test** asks the model for a one-word answer and shows whether it works.
  * **Retries:** network errors, 429 and 5xx are retried with backoff
    (default 2).
  * **Fallback** names other models to try in order. ASH falls back only
    while the failing model has called no tool, so nothing is done twice;
    each fallback is written to the server log.
  * A **proxy** per model.
* **MCP servers.** A form (streamable HTTP or HTTP+SSE, or a local command;
  headers, headers from a secret, OAuth client and endpoints, skipping TLS
  verification, a timeout) or pasted Claude Desktop JSON. **Test** lists
  every tool with a switch to offer it to agents or not, and the gate's
  verdict on it. OAuth login and the **ticket tool** are set here too.
* **Agents.** One card per role (planner, workers, reporter, chat). Each has:
  * the model it uses and its limits;
  * its **instructions**, built-in or replaced, with a way back to the
    built-in ones;
  * **standing instructions** added after them;
  * the **tools it may use**: each ASH analysis tool, skills, each MCP
    server.

  Standing instructions for every role, the check budget and the case
  database are set here too.
* **Approvals.** Ordered rules: the first enabled match decides. A rule
  matches the tool name (glob or regex) or the call's arguments (contains or
  regex) and allows, asks or denies. It can tell the model why it was
  denied, and set its own wait and what happens when nobody answers. Below
  them sit the default wait and timeout action, and the simple glob rules.
* **Replies.** The model, length, steps, and the reply instructions
  themselves.
* **Skills.** Install from GitHub, update, enable, remove, write. An editor
  covers `SKILL.md` and every file beside it. Usage shows how often agents
  loaded each skill, and in how many cases.
* **Notifications.** Slack or Teams incoming webhooks, or any JSON webhook,
  for: a draft is ready, a call waits for approval, a decline, a failure,
  the planner concluded. Each channel can send a test; links point at the
  address you give.
* **Keys & secrets.** Every value the config reads by variable name, and
  whether each comes from the environment, is stored, or is missing.
* **General.** The output language (replies, summaries, facts, chat; commands
  and metric names stay as they are) and a global proxy for models, MCP,
  GitHub and notifications.

**Server log** (linked from Settings) follows what `ashx serve` writes:
startup, case status changes, approvals, errors, model fallbacks.

Keys are never written to `ash.json`, so the file can still be shared. A key
entered in the browser goes to `~/.config/ash/secrets.json` (`$ASH_SECRETS`),
mode 0600, under its variable name. A variable set in the environment of
`ashx` takes precedence, and the CLI reads the same store. `ash.json` itself
is rewritten with mode 0600, and the previous version is kept as
`ash.json.bak`. Secrets already in the file (MCP header values, env values,
client secrets) are shown masked; a masked value sent back means "keep it".
Editing is refused when `serve` listens beyond loopback.

```json
"agents": {
  "workers": 3,
  "planner": "claude", "worker": "claude-fast", "reporter": "claude", "chat": "claude",
  "max_intents": 24,
  "approval": { "tickets__search_*": "allow", "kb__*": "ask" }
},
"skills": { "dirs": ["skills"], "disabled": [] }
```

## Known limits

* The web interface shows a reply when it is complete, not as it is written:
  the `llm` clients return a whole conversation, and streaming tokens would
  mean changing that interface for both providers.
* `iostat` column indexes assume the sysstat 12+ extended layout. `%util` is
  read from the last column and survives every version; the rest would need a
  second rule set for the pre-12 layout.
* Values above 2^53 lose precision (`wsrep_cluster_conf_id` when disconnected);
  everything is a `float64`.
* `df` and `lsof` rules assume mount points and paths without spaces.
* Rate guards in the derived *features* are written `max(0.001, x)`, so a ratio
  whose denominator is genuinely zero comes back as a very large number rather
  than as missing. The classifiers that read those ratios carry an
  `applies_when` gate for exactly this reason; a new one should too.
* `shape` and `imbalance` are scale-free by construction, so they will describe
  the shape of a metric that is negligible in absolute terms (iowait
  "fluctuating" between 0.0% and 0.3%). Read them next to the level group,
  which is why every classifier that has a shape group also has one.
* The two pt-stalk iterations in a directory are concatenated into one series,
  so a change between them can read as a `step`. That is usually real, but it
  is a 30-second gap and not a continuous observation.
