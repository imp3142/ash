# Obvious actions

An obvious action is something worth saying about a collection whether or not
stage #4 finds a precedent. Some findings need no resemblance to a past ticket:
a writable replica, an account without a password, THP on a database host, a
datadir at 99%. Each one breaks a rule applied to every server, or has one
remedy nobody would argue with. Leaving it out of a reply because no stored
ticket matched would be a failure of the reply, not caution.

Actions are evaluated straight off the classifier vector, plus the cluster
memberships where they help. The fired ones are reported by `ashx match`,
`ashx select`, `ashx solve` (including its "Sorry Dave" decline), the web
interface's *Obvious actions* tab and the MCP `analyse_collection` brief. The
stage #5 instructions tell the model to carry every one into the reply.

## Three kinds

| kind | means | read as |
|---|---|---|
| `violation` | a configuration against good practice | true of the server, not of today's incident; fixing it may not fix what was reported |
| `remedy` | the dead-clear fix for something the collection shows happening | the evidence and the action are one step apart |
| `rule_of_thumb` | established advice that fits this server's circumstances (`innodb_flush_neighbors=0` on flash) | a recommendation with a stated condition and a published source, never a fault |

A rule of thumb must cite its `source`, and its `when` must encode the
condition the source states. A rule that holds "on SSD" fires only where the
collection shows flash (`io.media`), not everywhere.

Keep them honest. If the action needs a judgement the collection cannot
support ("raise max_connections, unless it is a pile-up"), it is not obvious,
and it belongs to the diagnosis instead.

## A pack

```json
{
  "pack": "host",
  "description": "...",
  "actions": [
    {
      "name": "action.thp_stalling",
      "title": "Transparent huge pages are on and the kernel is compacting for them",
      "kind": "remedy",
      "severity": "high",
      "labels": ["memory", "kernel"],
      "when": "min({@memory.thp.enabled}, probor({@memory.thp_allocation.heavy}, {@memory.compaction_pressure.frequent}))",
      "applies_when": "",
      "min": 0.5,
      "do": "echo never > /sys/kernel/mm/transparent_hugepage/enabled ...",
      "why": "Compaction for THP runs in the context of the faulting thread ...",
      "cost": "online; persistence needs the next boot",
      "evidence": ["os.thp", "@memory.thp_allocation"],
      "supersedes": ["action.thp_enabled"]
    }
  ]
}
```

| field | |
|---|---|
| `name`, `title` | required. Names start with `action.` by convention |
| `kind` | `violation` or `remedy` |
| `severity` | `critical`, `high`, `medium` or `low`: how urgently, not how likely |
| `labels` | required, one or more from a closed vocabulary: `innodb`, `replication`, `galera`, `connections`, `locking`, `optimizer`, `observability`, `security`, `durability`, `consistency`, `availability`, `version`, `memory`, `storage`, `network`, `cpu`, `kernel`, `capacity`, `limits`, `performance`, `application`, `collection`. Closed so that a reader filtering fifty actions finds them under one name, not three synonyms |
| `source` | a URL where the advice is published; required for a rule of thumb |
| `when` | a fuzzy expression whose value is the degree to which the action holds, written as in a classifier's fuzzy group. `{@classifier.modifier}`, `{@classifier.band+}` and `{feature}` work as they do there; `{#cluster.name}` reads a cluster membership and works only here |
| `applies_when` | optional gate. An action that does not apply is not reported, which differs from one whose evidence is missing |
| `min` | the degree at which it is reported; default 0.5. A half-true obvious action is not obvious |
| `do` | the action, in the engineer's terms: the command, the setting, the order |
| `why` | the rule it rests on |
| `cost` | what doing it takes (online, restart, remount, a change window) so nobody discovers that by doing it |
| `evidence` | what to show beside it: feature selectors (accessors allowed, e.g. `os.mem.available_bytes.min`) or `@classifier` (its label) / `@classifier.modifier` (its degree). Missing values are left out; an instanced feature shows its three largest instances |
| `supersedes` | actions this one makes redundant. When both fire, only this one is reported, so a reply does not say the same thing twice at two strengths |

## Outcomes

- A classifier that does not apply contributes 0, as in any expression, so an
  action on replicas is silent on a standalone server.
- A `when` that cannot be evaluated (a feature the collection lacks) makes the
  action *unknown*. It is not reported, and it is not counted as passing.
- Results come back fired first, most severe first, then by degree.

## Validation

`ashx validate` checks every action: kind, severity, labels against the
vocabulary, a source on every rule of thumb, that `when` exists,
that `do` and `why` are both written, that every feature, classifier,
modifier and cluster referenced exists, single-band negations (write
`fnot({@x.band+})`), evidence references, and `supersedes` targets.

Watch the band order when writing `+`. It sums a band and every band declared
after it, which means "this or worse" only in a group authored best-first. A
few groups are authored worst-first (`io.saturation`, `saturation.*`,
`memory.non_huge_headroom`). There, write the bands out with
`probor({@x.severe}, {@x.moderate})`.
