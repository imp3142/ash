# ASH classifiers — schema reference

Stage #2. A classifier is a named **dimension** with graded **modifiers** — not
a flag. "CPU Usage" is one classifier whose modifiers are `idle / low /
moderate / high / saturated` on one axis and `steady / fluctuating / spiky /
rising / falling / step` on another, so a problem can be *high and fluctuating*
at once.

Every modifier carries a membership degree in `[0,1]`. That is deliberate: the
degrees are what stage #3 clusters on and what stage #4's t-norms consume, so
the fuzziness has to start here rather than be invented later.

```json
{
  "pack": "cpu",
  "description": "one line about the group",
  "classifiers": [ { /* classifier */ } ]
}
```

## The classifier

| field          | required | meaning |
|----------------|----------|---------|
| `name`         | yes | Dotted name, e.g. `cpu.usage`. Expressions reference it as `{@cpu.usage.high}`. |
| `title`        | yes | Human title, e.g. "CPU Usage". |
| `doc`          | no  | What the dimension means and how to read it. This is the text a model gets, so it says why the number matters, not where it came from. |
| `tags`         | no  | `cpu`, `io`, `saturation`, `composite`, `algorithm`, `sizing`, … |
| `metric`       | no  | An expression over features (the stage #1 language, unchanged). May yield a scalar or a series. |
| `unit`         | no  | Unit of the metric. |
| `applies_when` | no  | Gate expression. Zero → **not applicable**, reported distinctly from unknown. |
| `requires`     | no  | Extra feature selectors that must resolve. |
| `groups`       | yes | The axes. |

Modifier names must be unique across a classifier's groups, because
expressions address them as `{@classifier.modifier}` without naming the group.

### Normalisation belongs in the metric

A raw load average is not comparable between a 4-core and a 96-core host, so
the metric is written normalised and the bands are written against the
normalised quantity:

```json
{ "name": "cpu.load_average",
  "metric": "{os.load.1m} / max(1, {os.cpu.virtual})",
  "unit": "ratio" }
```

The same applies to `mysql.concurrency` (Threads_running per CPU),
`memory.buffer_pool_sizing` (share of RAM), `innodb.checkpoint_age_pct` (share
of the maximum) and `cpu.run_queue`. Whenever a threshold would otherwise
depend on the size of the machine, the division goes in the metric.

## Groups

A group is one axis. Its `type` decides how evidence becomes degrees.

### `bands` — fuzzy levels over a scalar (the default)

`of` reduces a series metric to the scalar the group reads: any stage #1
accessor (`avg` — the default — `max`, `min`, `p95`, `last`, `slope`, `delta`,
…). One classifier can therefore band the same metric twice, once on the
average and once on the peak.

Membership shapes, exactly one per modifier:

| shape | meaning |
|-------|---------|
| `"up": [a, b]`         | 0 at or below a, 1 at or above b |
| `"down": [a, b]`       | 1 at or below the lower bound, 0 at or above the upper |
| `"band": [a, b, c, d]` | trapezoid: rises a→b, flat b→c, falls c→d |
| `"at": [a, b, c]`      | triangle peaking at b |
| `"eq": v`              | crisp equality |
| `"when": "expr"`       | the expression's value is the degree, clamped |

Endpoints of `up` and `down` are sorted, so writing them in either order means
the same thing; `band` and `at` must be non-decreasing and the validator checks
it. Adjacent bands are meant to overlap — that overlap is what makes a value
near a boundary report `high=0.6 moderate=0.4` instead of flipping.

```json
{ "name": "level",
  "modifiers": [
    { "name": "idle",      "down": [2, 6] },
    { "name": "low",       "band": [2, 6, 20, 35] },
    { "name": "moderate",  "band": [20, 35, 55, 70] },
    { "name": "high",      "band": [55, 70, 85, 92] },
    { "name": "saturated", "up":   [85, 95] }
  ] }
```

If every modifier scores zero the group reports `<name>:none`, which means the
declared bands do not cover the value — an authoring gap, not missing data.

### `algo` — the classifications that are procedures

Some classifications cannot be written as a threshold on one number: the
*shape* of a series, the *spread* across the instances of a feature, or a
*relationship* between two series. Each algorithm publishes the statistics
behind its verdict, so a reader can always re-derive it.

| `algo` | modifiers | what it does |
|--------|-----------|--------------|
| `shape` | `constant steady fluctuating spiky rising falling step trending` | Robust descriptors (CV, Mann-Kendall τ, Theil–Sen slope, MAD outlier fraction, best two-run split) combined so that a trend and a fluctuation damp each other: a rising line is not "fluctuating" merely because its variance is large. |
| `trend` | `rising flat falling` | τ and relative change only, for when direction is all that matters. |
| `variability` | `constant steady variable erratic` | CV bands. |
| `burstiness` | `smooth bursty very_bursty` | Peak and p95 against the median. |
| `duty_cycle` | `never rarely intermittently mostly always ever` | Fraction of samples above `threshold` — the honest way to describe an intermittent problem. |
| `bimodality` | `unimodal bimodal` | 1-D 2-means. Requires separation in sd, a gap that is a real fraction of the level, *and* both clusters populated — so quantisation and single outliers do not read as a second mode. |
| `changepoint` | `stable shifted` | Best mean-shift split, reported with its time. Distinguishes "always like this" from "something happened during the collection". |
| `imbalance` | `balanced mild severe concentrated` | Compares the instances of `over` against each other, reduced by `of`. An average hides one pinned core or one hot device completely. |
| `correlate` | one per candidate, plus `none` | Ranks `candidates` by how well each tracks the metric. Attribution rather than description. |
| `scalability` | `scaling plateau collapse` | Bins `y` (throughput) by quartiles of `x` (concurrency). Throughput falling as concurrency rises *is* saturation, whatever the utilisation numbers say. |
| `periodicity` | `periodic aperiodic` | Autocorrelation of the detrended series; the highest peak among lags that fit three times into the capture, against the white-noise band 1.96/√n. Publishes `period_s`. A checkpoint cycle, a cron job, a monitoring poll. Needs 12 samples. |
| `residual` | `explained unexplained excess deficit drift_up drift_down` | Robust (Huber) regression of the metric on its `candidates` -- the drivers that should explain it -- within the capture. `explained`/`unexplained` follow R² over the samples the fit trusts; `excess`/`deficit` are the share of samples more than `threshold` (default 3) robust sigmas above or below the line; `drift_up`/`drift_down` are a significant trend in what is left. Publishes the coefficients (`coef_<candidate>`), `r2`, `peak_z` and `drift_sigma`. Latency that rose with no rise in IO, threads that piled up without the throughput to explain them. Needs 12 samples, and at least four per term. The line is learned from the capture itself, so a capture that is all incident has no calm baseline and shows little excess. |

**Trends are tested, not eyeballed.** `shape` and `trend` publish the
Mann-Kendall statistic with its p-value (`mk_p`), corrected for ties and for
lag-1 autocorrelation (`lag1_autocorrelation`, `effective_n`). Consecutive
samples of a status counter are far from independent, and without the
correction noise reads as a trend. `rising` and `falling` need p below 0.10,
and reach full degree at 0.01.

**Correlations are tested too.** `correlate` takes two options:
- **`"on": "changes"`** correlates first differences instead of levels. Two
  series that both drift correlate whatever drives them.
- **`"max_lag": N`** searches leads and lags of up to N samples and publishes
  `lag_s_<candidate>`. A positive value means the candidate moves first.

A correlation only votes above the 95% chance level for its sample count.

**Counters are rebuilt across resets.** A feature marked `"counter": true`
is a cumulative counter. A restart or `FLUSH STATUS` inside the capture is
taken out before any accessor reads it, so `delta`, `rate`, `slope` and
`per_s` see a counter that never reset. `.resets` counts the restarts.
Classify a counter by its rate (`{x.per_s}` for its shape, `{x.slope}` or
`{x.rate}` for its level), never by its raw value, which is only "how much
since the server started".

```json
{ "name": "balance", "algo": "imbalance",
  "over": "os.cpu.percpu_idle_pct", "of": "avg",
  "modifiers": [{"name":"balanced"},{"name":"mild"},{"name":"severe"}] }

{ "name": "driver", "algo": "correlate",
  "candidates": [
    {"name": "io_wait",   "feature": "os.cpu.iowait_pct"},
    {"name": "row_locks", "feature": "mysql.status.Innodb_row_lock_current_waits"}
  ],
  "modifiers": [{"name":"io_wait"},{"name":"row_locks"},{"name":"none"}] }
```

### `match` — categorical features

Maps a string, enum or set feature onto modifiers by regex. Over an instanced
or set-valued feature every matching modifier fires, because the answer really
is a set: a host with an NVMe drive and a SATA disk is both.

```json
{ "name": "state", "from": "os.thp",
  "modifiers": [
    { "name": "enabled",  "match": ["(?i)^enabled"] },
    { "name": "disabled", "match": ["(?i)^(disabled|never)"] }
  ] }
```

### `rules` and `fuzzy` — expressions, including over other classifiers

Two primitives exist because writing these by hand went wrong twice.

**`{@classifier.band+}` — that band or any worse one.** Negating a single band
is almost always a mistake: `fnot({@cpu.usage.high})` reads as "CPU is not
high", but at 95% CPU the `high` band is *zero* (the value has moved on to
`saturated`), so the negation is satisfied and the composite asserts there is
no CPU saturation. Bands in a group are authored low to high and cover their
range, so their degrees sum to about 1; summing from a band upwards gives the
membership of "at least this bad". `ashx validate` rejects a `fnot()` on any
band that is not the last in its group and tells you to add the `+`.

**`"complement": true` — the residual of the group.** A composite's `none` was
written as a negation of its own evidence, which meant the evidence was listed
twice and the two lists drifted:

```
saturation.locking: none=1.00 severe=0.80
```

Both above 0.5 at once, because `none` checked row-lock contention while
`severe` also read the metadata-lock queue. A complement is `1 - max(the other
siblings)` and cannot disagree with them. Exactly one per group, no `when`, and
it goes last.

Each modifier carries a `when` expression. Under `rules` the result is crisp
(non-zero → 1); under `fuzzy` the value *is* the degree, clamped to `[0,1]`.
The metric is in scope as `{m}` and the group's reduced scalar as `{x}`.

`{@classifier.modifier}` reads another classifier's membership, which is what
makes a composite declarable rather than hard-coded. Fuzzy operators:
`min` (t-norm), `max` (t-conorm), `*` (product t-norm), `probor(a, b, …)`
(probabilistic sum `a+b-ab`), `fnot(x)` (`1-x`), `ramp(x, a, b)`.

```json
{ "name": "level", "type": "fuzzy", "modifiers": [
  { "name": "severe",
    "when": "probor(min({@io.write_latency.severe}, {@io.queue_depth.deep}), min({@io.blocked_processes.many}, {@cpu.iowait.high}))" },
  { "name": "none",
    "when": "min(fnot({@cpu.iowait.elevated}), fnot({@io.write_latency.poor}))" }
]}
```

A classifier that does not apply contributes 0 to such an expression rather
than poisoning it: a standalone server is not a Galera cluster with a problem.
A classifier that is *unknown* does propagate, because guessing there would
manufacture evidence.

## Three outcomes, not two

| outcome | meaning |
|---------|---------|
| decided | Degrees over the modifiers. |
| **not applicable** | `applies_when` was false. Galera classifiers on a standalone server, replication lag on a source, per-transaction ratios on a server with no transactions. |
| **unknown** | The metric or a required feature could not be extracted, with the reason attached. |

Keeping these apart is the point. On the reference collection 26 of 178
classifiers are not applicable and none are unknown; conflating either with
"healthy" would be an invented finding, and stage #4's ability to decline rests
on the distinction.

**Ratios need a gate.** A ratio whose denominator is near zero produces a large
number, not a small one: `innodb.fsync_amplification` on an idle server would
read "extreme". Every per-transaction and per-query ratio therefore carries an
`applies_when` on its denominator.

## Confidence

Reported per classifier, from the number of samples behind the metric: 20 or
more → 1.0, 8 → 0.8, 3 → 0.6, fewer → 0.4. A verdict drawn from the two
`SHOW ENGINE INNODB STATUS` captures in a pt-stalk iteration is not as strong
as one drawn from sixty `mysqladmin` samples, and the number says so.

## Output

`ashx classify -format json` emits, per classifier, the groups with their
scalar, their modifier degrees, the algorithm statistics (`-evidence`) and the
three-way outcome. `-vector` adds the flat `classifier.modifier → degree` map
that stage #3 consumes:

```
saturation.dominant.none_saturated    0.667
saturation.dominant.storage           0.333
saturation.headline.insufficient_evidence  1.000
```

Modifiers of inapplicable or unknown classifiers are omitted from the vector
rather than zeroed, so a cluster can never be matched on evidence that was
never collected.
