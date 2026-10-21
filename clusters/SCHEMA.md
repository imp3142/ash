# ASH clusters — schema reference

Stage #3. A cluster is a **minimal set of classifiers that forms a logical
entity**: "storage saturated, threads piling up, CPU idle" is one shape a
MySQL problem takes, and naming it is what lets an unseen collection be
recognised as another instance of it.

Membership is fuzzy and many-to-many by design. A new problem does not belong
to one cluster; it belongs 87% to one, 60% to another and 40% to a third, and
that whole profile is the answer — not its argmax.

```json
{
  "pack": "core",
  "description": "one line about the group",
  "clusters": [ { /* cluster */ } ]
}
```

## The cluster

| field | required | meaning |
|-------|----------|---------|
| `name` | yes | Dotted name, e.g. `cluster.io_bound_pileup`. |
| `title` | yes | Human title. |
| `doc` | no | What this shape is, and what distinguishes it from its neighbours. |
| `tags` | no | `resource`, `contention`, `incident`, `galera`, `non_finding`, … |
| `members` | yes | The classifiers that together make the cluster. |
| `excludes` | no | Modifiers whose presence argues against it. |
| `aggregate` | no | How members combine. Default `weighted_min`. |
| `discovered` | no | Provenance, set by `ashx cluster` on a proposed pack. |

## Members

```json
{ "classifier": "saturation.storage", "modifier": "severe",
  "or": ["moderate"], "weight": 1.0, "required": true, "min": 0.05,
  "doc": "why this member belongs" }
```

- **`weight`** (0–1, default 1) is how much this member can veto the cluster,
  not how much it votes. Under `weighted_min` a member contributes
  `1 - w(1-µ)`: at weight 1 an absent member sinks the cluster, at weight 0.25
  it can only pull the result down to 0.75.
- **`required`** members must be present and clear `min` (default 0.05) or the
  whole cluster scores zero. This is how a cluster says "without this it is not
  this problem".
- **The gate.** `-gate hard` (the default) vetoes below `min` and lets the
  cluster score freely above it: a step, so a required member at 0.049 scores
  0 and at 0.051 can let a `weighted_mean` cluster score 0.9. `-gate soft`
  keeps the veto but scales the degree by `(µ - min) / (0.5 - min)` until the
  member reaches 0.5, so a barely present required member makes a weak
  cluster. The gate is set for every cluster at once, never per cluster, so
  degrees stay comparable. `ashx eval -gate compare` is how to choose.
- **`or`** lists alternative modifiers of the same classifier, combined with a
  t-conorm (max). Severity bands are *alternatives*: a cluster that accepts
  only `severe` would fail to recognise a `moderate` instance of the same
  problem, which is the wrong answer — it is the same shape, less far along.

## Aggregates

| `aggregate` | formula | use for |
|-------------|---------|---------|
| `weighted_min` (default) | `min(1 - wᵢ(1-µᵢ))` | a conjunction of symptoms — the Gödel t-norm with weights as veto strength |
| `min` | `min(µᵢ)` | the plain Gödel t-norm |
| `product` | `∏(1 - wᵢ(1-µᵢ))` | independent symptoms, where each weak one should dilute the whole |
| `lukasiewicz` | `max(0, Σµᵢ - (n-1))` | the strictest standard t-norm |
| `weighted_mean` | `Σwᵢµᵢ / Σwᵢ` | a *family* of symptoms rather than a conjunction; needs a `required` member or it matches everything |

`excludes` are applied afterwards: each scales the result by `1 - w·µ`.

## Three numbers come back

```json
{ "cluster": "cluster.row_lock_contention", "degree": 0.87,
  "confidence": 1.0, "support": 1.0 }
```

- **`degree`** — how well the shape fits. This is the "87% of Cluster A".
- **`support`** — the share of member weight that could be evaluated at all.
- **`confidence`** — `support` × the mean confidence of the classifiers behind
  it. A cluster whose members rest on classifiers that did not apply to this
  collection can score a high degree on thin evidence, and saying so is the
  difference between an answer and a guess. `-min-confidence` rejects those.

A member that was **never evaluated** is not a zero. It is excluded from the
aggregate and counted against support; if it was `required`, the cluster is
vetoed outright with a reason. Scoring it as zero would let a cluster be
rejected on evidence nobody collected — the same invariant the storage layer
enforces.

## Matching a new problem

`ashx match -dir <new collection>` runs stages #1 and #2 in memory — the new
collection is a question, not a record, and is never written to the database —
then:

1. scores it against every cluster;
2. keeps those at or above `-cutoff` (0.4 by default; the design calls anything
   lower useless, and the right value is empirical);
3. ranks stored tickets by how strongly they share those clusters, weighted by
   how *distinctive* each shared cluster is in the corpus, plus overall profile
   similarity as a tie-break;
4. or declines, with a reason.

### Distinctiveness

A cluster every stored ticket belongs to cannot help choose between them —
"all these hosts have THP enabled" is true and useless. Each shared cluster is
therefore weighted by `log((N+1)/(1+n)) / log(N+1)`, floored at 0.1: near 1
when only one ticket belongs to it, near 0 when all do. With a handful of
stored tickets the frequency estimate is noisy, which is why the floor is there
rather than a hard zero.

### Similarity

The cosine of two classifier profiles over the modifiers **both** collections
decided, reported with the coverage that comparison rests on. A modifier
missing from one side was never established there, so scoring it as a zero
would manufacture a disagreement; it is left out of the cosine and counted
against coverage instead.

### Declining

```
No precedents proposed.
the closest cluster reached 22%, below the 40% cut-off: this problem does not
match a known shape well enough to propose precedents
```

This is a first-class outcome. Two of the curated clusters exist to make it
explicit rather than a failure to match anything:

- `cluster.healthy` — nothing is saturated, no contention, no incident
  evidence, and the collection is good enough to trust that. If the customer is
  nevertheless unhappy, the problem is somewhere this collection cannot see.
- `cluster.insufficient_evidence` — a truncated window, a
  just-restarted server, missing instrumentation. The right answer is to ask
  for a better capture.

## Discovery

`ashx cluster -db cases.db` does two things:

1. reports how well the **curated** clusters cover the stored history — a
   cluster no stored ticket belongs to cannot help match a new one;
2. proposes clusters from the data: k-medoids over cosine distance of the
   stored vectors, then for each group the modifiers most common inside it and
   least common outside it, capped at `-max-members` because a cluster is meant
   to be *minimal*.

Medoids rather than means, so a cluster's centre is an actual ticket — "the
case this group looks like" is a useful thing to name, and an averaged vector
is not.

What comes out is a **hypothesis**, written with its provenance
(method, member tickets, medoid) and tagged `discovered`. The design is explicit
that generated clusters need heavy human curation, so `-save` writes a pack for
you to read, rename, prune and commit — not to use as-is. With fewer than six
stored runs discovery refuses rather than describing an artefact of the sample.

## Validation

`ashx validate` checks that every cluster names a classifier that exists and a
modifier that classifier can actually produce, including every `or`
alternative. A cluster naming a modifier nobody produces can never match, and
it would fail silently — the worst way for a rule layer to be wrong. It also
flags weights outside `[0,1]`, duplicate members, unknown aggregates, a
`weighted_mean` with nothing required, and clusters with more than eight
members (probably two clusters).

It then prints **notes**, which are not problems but are what to look at when
curating: a cluster that repeats every member of another (whenever it matches,
the general one probably does too), two clusters sharing three quarters of
their classifiers, and a cluster that steps from 0 to a match as one required
member crosses its floor under the hard gate.
