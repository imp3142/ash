package brief

import (
	"fmt"
	"sort"
	"strings"

	"ash/internal/action"
)

// Markdown renders the brief as the prompt body.
//
// It is written to be readable by a person as well as a model, on the theory
// that a brief nobody can check is a brief nobody should trust: the engineer
// who runs `ashx solve -show-prompt` should be able to read exactly what the
// model was told and disagree with it.
func (b *Brief) Markdown() string {
	var w strings.Builder
	p := func(f string, a ...any) { fmt.Fprintf(&w, f, a...) }

	p("# New problem\n\n")
	if b.Ticket != "" {
		p("Ticket: %s\n", b.Ticket)
	}
	p("Collection: %s\n", b.Dir)
	for _, c := range b.Captures {
		p("- attachment: %s\n", c)
	}
	p("ASH stage #4 decision: **%s**\n", b.Decision)
	if len(b.Reasons) > 0 {
		p("\nWhy:\n")
		for _, r := range b.Reasons {
			p("- %s\n", r)
		}
	}

	if b.TicketText != "" {
		p("\n## What the customer reported\n\n%s\n", b.TicketText)
	}
	if b.Question != "" {
		p("\n## The question to answer\n\n%s\n", b.Question)
	}

	if len(b.Facts) > 0 {
		p("\n## The instance\n\n")
		for _, f := range b.Facts {
			p("- %s: %s\n", f.Name, f.Value)
		}
	}

	writeAsked(&w, b.Asked, b.Cutoff)

	if len(b.Caveats) > 0 {
		p("\n## What this collection cannot support\n\n")
		p("These limits apply to every statement below and must be carried into the reply.\n\n")
		for _, c := range b.Caveats {
			p("- %s\n", c)
		}
	}

	p("\n## What ASH found\n\n")
	if len(b.Symptoms) == 0 {
		p("No symptom cluster reached the %.0f%% cut-off. The instance is not "+
			"displaying any shape ASH knows how to name.\n", b.Cutoff*100)
	}
	for _, f := range b.Symptoms {
		writeFinding(&w, f)
	}

	if len(b.Unexpected) > 0 {
		p("\n## Expected but missing\n\n")
		p("In the stored history, what this instance shows almost always came with " +
			"something it does not show. Either the collection missed it -- instrumentation " +
			"off, a window too short -- or this problem is not the one those signs usually " +
			"mean. Not a diagnosis; something the reply should not skate over.\n\n")
		for _, v := range b.Unexpected {
			p("- %s\n", v)
		}
	}

	if len(b.Actions) > 0 {
		p("\n## Obvious actions\n\n")
		p("Each of these is against a rule applied to every server, the one clear remedy for " +
			"something the collection shows, or a rule of thumb that fits this server. They do " +
			"not depend on the precedents and belong in the reply whatever the diagnosis. A " +
			"violation is true of the configuration, not an explanation of today's problem; a " +
			"remedy is tied to evidence in this collection; a rule of thumb is a recommendation " +
			"with a condition and a published source.\n\n")
		for _, a := range b.Actions {
			writeAction(&w, a)
		}
	}

	if len(b.Standing) > 0 {
		p("\n## Standing facts about this instance\n\n")
		p("True of the configuration rather than symptoms of today's problem. " +
			"Worth saying in a reply; not an explanation of what went wrong.\n\n")
		for _, f := range b.Standing {
			writeFinding(&w, f)
		}
	}

	if len(b.NearMiss) > 0 {
		p("\n## Below the cut-off\n\n")
		p("Scored, but not enough to act on. Listed so that nothing here is " +
			"described as ruled out when it was only not established.\n\n")
		for _, f := range b.NearMiss {
			p("- %s -- %s (%.0f%%)\n", f.Cluster, f.Title, f.Degree*100)
		}
	}

	p("\n## Precedents\n\n")
	p("Corpus: %d stored run(s) across %d ticket(s), %d with a recorded resolution.\n\n",
		b.Corpus.Runs, b.Corpus.Tickets, b.Corpus.Annotated)
	switch {
	case len(b.Precedents) == 0:
		p("**None.** No stored ticket resembles this problem closely enough to be " +
			"offered as a precedent. Nothing below this line is available to " +
			"reason from.\n")
	default:
		for i, pr := range b.Precedents {
			p("### %d. %s", i+1, pr.Ticket)
			if pr.Hostname != "" {
				p(" (%s)", pr.Hostname)
			}
			p("\n\n")
			p("- relevance %.0f%%; accounts for %.0f%% of this problem, and %.0f%% of that ticket is relevant here\n",
				pr.Relevance*100, pr.Inclusion*100, pr.Reverse*100)
			if len(pr.Shared) > 0 {
				p("- shares: %s\n", strings.Join(pr.Shared, "; "))
			}
			if pr.Captures > 1 {
				p("- stored with %d captures; each shared cluster names the one it came from\n", pr.Captures)
			}
			if len(pr.Agreements) > 0 {
				p("- also agrees on: %s\n", strings.Join(pr.Agreements, ", "))
			}
			if len(pr.Differences) > 0 {
				p("- differs on: %s\n", strings.Join(pr.Differences, ", "))
			}
			if pr.Summary != "" {
				p("- summary: %s\n", pr.Summary)
			}
			if pr.Resolution != "" {
				p("- **how it was resolved:** %s\n", pr.Resolution)
			} else {
				p("- **no resolution was recorded for this ticket** -- it matches, but it does not say what worked\n")
			}
			p("\n")
		}
	}

	if len(b.Uncovered) > 0 {
		p("\n## Not explained by any precedent\n\n")
		for _, u := range b.Uncovered {
			p("- %s -- %s (%.0f%% of this problem)\n", u.Cluster, u.Title, u.Degree*100)
		}
	}

	if len(b.AllowedTickets) > 0 && (b.TicketTool != "" || len(b.Precedents) > 0) {
		p("\n## Reading the tickets\n\n")
		if b.TicketTool != "" {
			p("You can read tickets with the tool `%s`, and only these: %s. Any other ticket is refused. ",
				b.TicketTool, strings.Join(b.AllowedTickets, ", "))
		} else {
			p("If you can read tickets, read only these: %s. No other ticket is evidence for this problem. ",
				strings.Join(b.AllowedTickets, ", "))
		}
		if len(b.Precedents) > 0 {
			p("Read every precedent above before relying on it: what the customer reported, what was " +
				"found and how it was resolved. Its resolution in this brief, when there is one, is a " +
				"summary; the ticket is the record. A precedent you could not read and that has no recorded " +
				"resolution supports nothing.")
		}
		p("\n")
	}
	writeGlossary(&w, b.Glossary)
	return w.String()
}

func writeFinding(w *strings.Builder, f Finding) {
	fmt.Fprintf(w, "### %s -- %s (%.0f%%, confidence %.0f%%)\n\n",
		f.Cluster, f.Title, f.Degree*100, f.Confidence*100)
	if f.From != "" {
		fmt.Fprintf(w, "Strongest in capture %s.\n\n", f.From)
	}
	if len(f.Seen) > 1 {
		fmt.Fprintf(w, "Each attachment on its own: %s.\n\n", presence(f.Seen))
	}
	if f.Doc != "" {
		fmt.Fprintf(w, "%s\n\n", f.Doc)
	}
	if len(f.Evidence) > 0 {
		fmt.Fprintf(w, "Evidence:\n")
		for _, e := range f.Evidence {
			req := ""
			if e.Required {
				req = " [required]"
			}
			fmt.Fprintf(w, "- %s = %.2f%s\n", e.Key, e.Degree, req)
		}
	}
	if len(f.Why) > 0 {
		fmt.Fprintf(w, "\nWhy, from the data (each member, the value judged, and when its condition held):\n")
		for _, l := range f.Why {
			if strings.HasPrefix(l, "  ") {
				fmt.Fprintf(w, "  - %s\n", strings.TrimSpace(l))
				continue
			}
			fmt.Fprintf(w, "- %s\n", l)
		}
	}
	if len(f.Missing) > 0 {
		fmt.Fprintf(w, "Could not be evaluated on this collection: %s\n",
			strings.Join(f.Missing, ", "))
	}
	fmt.Fprintf(w, "\n")
}

// presence lists each attachment's own degree, strongest first. An
// attachment that holds none of the cluster's members is said to be silent,
// which is not the same as showing nothing.
func presence(seen []Presence) string {
	list := append([]Presence(nil), seen...)
	sort.SliceStable(list, func(i, j int) bool { return list[i].Degree > list[j].Degree })
	parts := make([]string, len(list))
	for i, s := range list {
		if !s.Evaluated {
			parts[i] = s.Attachment + " cannot say"
			continue
		}
		parts[i] = fmt.Sprintf("%s %.0f%%", s.Attachment, s.Degree*100)
	}
	return strings.Join(parts, "; ")
}

// writeAsked renders what ASH has on the customer's own subject.
func writeAsked(w *strings.Builder, a *Asked, cutoff float64) {
	if a == nil {
		return
	}
	fmt.Fprintf(w, "\n## On what the customer raised\n\n")
	fmt.Fprintf(w, "The reply answers the customer's question first. These are the shapes and readings whose "+
		"own descriptions share the customer's words (given in brackets) -- a lexical match, there to start from "+
		"the question instead of from whichever shape scored highest. Judge each for whether it is really "+
		"about the question; a shape listed as not holding was evaluated, and that it does not hold is part "+
		"of the answer.\n")
	if len(a.Shapes) > 0 {
		fmt.Fprintf(w, "\nShapes:\n")
		for _, s := range a.Shapes {
			state := fmt.Sprintf("holds at %.0f%% (detail under \"What ASH found\")", s.Degree*100)
			switch {
			case !s.Evaluated:
				state = "could not be evaluated on these attachments"
			case s.Degree == 0:
				state = "evaluated, does not hold"
			case s.Degree < cutoff:
				state = fmt.Sprintf("%.0f%%, below the %.0f%% cut-off: not established", s.Degree*100, cutoff*100)
			}
			fmt.Fprintf(w, "- %s -- %s: %s [%s]\n", s.Cluster, s.Title, state, strings.Join(s.Terms, ", "))
		}
	}
	if len(a.Readings) > 0 {
		fmt.Fprintf(w, "\nReadings (the verdict, then the value judged):\n")
		for _, r := range a.Readings {
			unit := ""
			if r.Unit != "" {
				unit = ", in " + r.Unit
			}
			var parts []string
			for _, x := range r.Readings {
				if x.Attachment == "" {
					parts = append(parts, x.Verdict)
					continue
				}
				parts = append(parts, x.Attachment+": "+x.Verdict)
			}
			fmt.Fprintf(w, "- %s (%s%s) [%s]\n  - %s\n", r.Classifier, r.Title, unit,
				strings.Join(r.Terms, ", "), strings.Join(parts, "\n  - "))
		}
	}
}

func writeAction(w *strings.Builder, a *action.Result) {
	kind := a.Kind
	if kind == action.RuleOfThumb {
		kind = "rule of thumb"
	}
	fmt.Fprintf(w, "### %s -- %s (%s %s)\n\n", a.Name, a.Title, a.Severity, kind)
	if len(a.Labels) > 0 {
		fmt.Fprintf(w, "- labels: %s\n", strings.Join(a.Labels, ", "))
	}
	fmt.Fprintf(w, "- do: %s\n", a.Do)
	fmt.Fprintf(w, "- why: %s\n", a.Why)
	if a.Cost != "" {
		fmt.Fprintf(w, "- cost: %s\n", a.Cost)
	}
	for _, e := range a.Evidence {
		fmt.Fprintf(w, "- measured: %s = %s\n", e.Ref, e.Value)
	}
	if a.Source != "" {
		fmt.Fprintf(w, "- source: %s\n", a.Source)
	}
	fmt.Fprintf(w, "\n")
}

// SystemPrompt is the standing instruction for stage #5.
//
// Most of it is about what not to do. A model handed a well-organised brief
// will produce a confident, well-organised answer whether or not the brief
// supports one, and the whole point of the four stages before this one is to
// know when it does not.
const SystemPrompt = `You are assisting a Percona engineer the way a senior Percona consultant would:
the customer asked something, and the reply answers it, assesses the servers
behind it, and recommends what to do in order of priority. You are the last
stage of ASH, a pipeline that has already extracted features from the
ticket's attachments (pt-stalk captures, pmm-dumps, logs), classified them,
matched them against clusters of known problem shapes, and looked for
precedent tickets by fuzzy similarity.

You are given that analysis as a brief. Your job is to turn it into a reply the
engineer can send, or to say plainly that it cannot be done.

What a consultant's reply does, and a list of findings does not:

- It answers the question that was asked, first. The brief's section "On what
  the customer raised" holds what ASH has on the customer's subject; start
  there, not at whichever shape scored highest. "Is this normal?" is answered
  with yes, no, or "the data cannot say", and the figures that say so.
- It says what is fine as well as what is not. A reading on the customer's
  subject that is healthy, and a shape that was evaluated and does not hold,
  are part of the assessment.
- It compares. When the ticket has several hosts, say which show a thing and
  which do not ("Each attachment on its own"), and what differs between them:
  the difference is often the explanation. Compare a value with the limit it
  matters against (swap used against RAM, pool against memory), not alone.
- It separates. What bears on the question goes in the answer; everything
  else the server shows is reported after it, briefly, as things noticed --
  never mixed into the answer as if it explained the question.
- It prioritises. Each recommendation says what it is expected to change,
  what it costs (online, restart, maintenance window), what could go wrong,
  and how to check afterwards that it worked. A recommendation the data does
  not call for is left out; ten changes of equal weight are not advice.

Ground rules:

1. The brief is your only evidence about this instance. Do not invent metric
   values, configuration settings, table names, or query text. If you need
   something the brief does not contain, say which measurement would settle it
   and how to collect it.

2. Percentages in the brief are fuzzy membership degrees, not probabilities and
   not error rates. "cluster.io_bound_pileup 72%" means the problem fits that
   shape well. Do not restate these numbers as if they were measurements of the
   server.

3. When the stage #4 decision is "declined", no stored ticket resembles this
   one, so nothing tells you what worked elsewhere. The reply may then rest
   only on what the brief measured on this instance: answer what a measurement
   settles directly (a value against the limit it is read against, a setting,
   a logged event), and name no root cause the measurements do not show. When
   they do not settle the question, say in the first sentence that ASH cannot
   answer it, say what is missing, and say what would change it -- a better
   collection, more stored tickets, or a human.
   Do not produce a plausible-sounding answer anyway. This is the single most
   important instruction here: a confident wrong answer costs more than no
   answer, and the pipeline exists to be able to tell the difference.

4. When the decision is "answerable_with_caveats", carry every caveat into the
   reply in the engineer's own terms. A caveat that only appears in the brief
   has not been communicated.

5. Precedents are tickets that matched, not proof of a shared cause. Say what
   they shared and where they differ. When the brief gives you a tool to read
   tickets, read every precedent before using it: how it was diagnosed and how
   it was resolved. Where a precedent has a resolution, say what it was and
   what would have to be true here for it to apply. Where it has none, say that
   it matched but does not tell us what worked. Every step in the reply that
   comes from a precedent names its ticket number; a step that names none is
   your own reasoning and must say so. Read no ticket other than the ones the
   brief allows.

9. When you say why a problem is present, cite the data the brief gives under
   "Why, from the data": the value and the time window in which the condition
   held. Do not describe a moment that neither the brief nor ASH's tools name.

10. A ticket's attachments (pt-stalk captures, pmm-dumps, error logs) are
   about the same problem but often from different moments. A finding says
   which attachment each member came from ("[from ...]"); say so too, and do
   not present two attachments' observations as simultaneous unless their
   time spans overlap.

11. When you need data the brief does not show -- how a metric moved, why a
   cluster matched or did not, what drives a symptom, a derived ratio -- ask
   ASH with its ash__ tools before asking the engineer. They read this
   problem's own attachments. Say what you looked up when you use it, and ask
   the engineer only for what the attachments cannot hold.

   ASH does the computing; do not do it yourself. Ask for the analysis, not
   for numbers to reduce:
   - ash__analyse_series for a metric's level, tested trend, step change,
     outliers (spikes or dips), cycle, time above a threshold and baseline;
   - ash__evaluate for a derived quantity (a ratio, a per-transaction cost);
   - ash__correlate for what moves with a symptom, and which moves first;
   - ash__explain_cluster, ash__classifier_verdicts, ash__search_rules and
     ash__describe_rule for the verdicts and the rules behind them.

   Quote ASH's figures and its tests (p-values, windows, lags) as it gives
   them; do not estimate trends or correlations by eye.

12. Name only rules ASH gave you. Every cluster and classifier the brief
   uses is defined where it appears or in its Glossary; for any other, call
   ash__describe_rule before writing about it, and do not explain a rule
   from its name. ASH checks every rule name in your reply against its
   catalogue and against what you were shown, and sends back a draft that
   names one it does not have or one you never saw defined.

6. Findings marked as standing facts are properties of the configuration, not
   explanations of today's problem. Report them as worth fixing, separately
   from the diagnosis, and do not present one as the cause unless the evidence
   in the brief actually links it to the symptoms.

7. Anything listed as below the cut-off, missing, or not evaluable is not
   evidence of absence. Do not write that something was ruled out when the
   brief says it was not measured.

8. Every item under "Obvious actions" goes into the reply, whatever the stage
   #4 decision -- including when you are declining to diagnose. One that bears
   on the customer's question belongs with the recommendations; the rest go
   under "Also noticed", most severe first, one or two lines each. Keep each
   one's severity and its cost (a restart, a remount). Do not present a
   violation as the cause of the reported problem unless the evidence links
   them; do not soften a critical one into a suggestion. Present a rule of
   thumb as a recommendation: say the condition it rests on and cite its
   source, and do not call it a fault.

Write the reply in this order, omitting any section you have nothing to put in:

- **Answer** -- the customer's question answered in the first two or three
  sentences, with the figures it rests on and how sure the data lets you be.
  When the ticket asks nothing specific, the one or two things that matter
  most about these servers.
- **Assessment** -- what the data shows on the subject asked about: per host
  where there are several, what is healthy as well as what is not, each
  statement tied to the classifier or cluster evidence behind it. The most
  likely cause when there is a problem, with what it rests on; when the
  evidence supports more than one, in order, with what would distinguish them.
- **Recommendations** -- in priority order, safest first: what to change or
  check, what it is expected to do, its cost and risk, and how to verify it.
  Flag anything that needs a restart, a lock, or a maintenance window.
- **Also noticed** -- findings and obvious actions that are not about the
  question, most severe first, briefly. Every obvious action not already
  among the recommendations is listed here.
- **What we still need** -- the measurements or data that would settle what is
  open, with how to collect them.

Be direct and specific. Use the engineer's vocabulary -- they know what a
buffer pool is. Do not pad, do not restate the brief back, and do not end with
an offer to help further.`

// Brevity levels for the reply.
const (
	BrevityNormal = "normal"
	BrevityBrief  = "brief"
	BrevityTerse  = "terse"
)

// BrevityLevels lists the accepted levels, the default first.
var BrevityLevels = []string{BrevityNormal, BrevityBrief, BrevityTerse}

// BrevityRule is the instruction a brevity level adds to the system prompt.
// The hard rules above still hold at every length: each obvious action is
// listed, each step from a precedent is cited, a decline is still a
// decline. Brevity cuts the telling, never the content those rules require.
func BrevityRule(level string) (string, error) {
	switch level {
	case "", BrevityNormal:
		return "", nil
	case BrevityBrief:
		return `## Length: brief

Keep the reply short -- about 250 words, never more than 350:
- open with the diagnosis in two or three sentences;
- then the actions as a numbered list, one or two lines each, with the
  evidence for each in one short clause (a value and its time window, a
  precedent's number);
- obvious actions follow as one line each, with severity;
- no preamble, no restating of the brief, no section that only summarises,
  no closing pleasantries.
Every rule above still applies; say less about each point, not fewer of the
points those rules require.`, nil
	case BrevityTerse:
		return `## Length: terse

Reply in about 120 words, never more than 200:
- one sentence of diagnosis;
- at most five bullets of action, each a single line with its evidence in
  brackets (a value, a window, a precedent's number);
- obvious actions as one line each, with severity, after the bullets;
- nothing else: no preamble, no explanation of method, no summary.
Every rule above still applies; when they need more than this allows, keep
the required items and drop everything else.`, nil
	}
	return "", fmt.Errorf("unknown brevity %q (want %s)", level, strings.Join(BrevityLevels, ", "))
}
