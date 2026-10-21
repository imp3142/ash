package main

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"ash/internal/llm"
)

// ASH's own tools for the model drafting a reply. The brief is a summary;
// a model that wants to know more -- how a series moved, why a cluster
// matched, what a classifier means -- can ask ASH instead of asking the
// engineer. Every tool reads the problem already analysed for this reply,
// in this process: nothing outside it, no filesystem, no other ticket.

// ashToolPrefix names ASH's tools the way MCP tools are named,
// "<server>__<tool>".
const ashToolPrefix = "ash__"

// maxToolOutput bounds one tool result: a model reads every byte.
const maxToolOutput = 16000

// ashTools builds the tools over an analysed problem. lock guards the
// resolver, which is not safe for concurrent use; s supplies the rule
// catalogue.
func ashTools(s *server, p *problem, lock sync.Locker) []llm.Tool {
	if lock == nil {
		lock = &sync.Mutex{}
	}
	pick := func(attachment string) (*problem, error) {
		if attachment == "" || len(p.captures) <= 1 {
			return p, nil
		}
		var names []string
		for _, c := range p.captures {
			if c.Name == attachment || strings.HasSuffix(c.Name, "/"+attachment) {
				return c.p, nil
			}
			names = append(names, c.Name)
		}
		return nil, fmt.Errorf("no attachment %q; the attachments are %s", attachment, strings.Join(names, ", "))
	}
	attachmentProp := `"attachment": {"type": "string", "description": "which attachment to read, by the name the brief gives it; empty is the primary one"}`

	tool := func(name, desc, schema string, call func(ctx context.Context, in json.RawMessage) (any, error)) llm.Tool {
		return llm.Tool{Name: ashToolPrefix + name, Description: desc, Schema: json.RawMessage(schema),
			Call: func(ctx context.Context, in json.RawMessage) (string, error) {
				out, err := call(ctx, in)
				if err != nil {
					return "", err
				}
				if s, ok := out.(string); ok {
					return clip(s), nil
				}
				b, err := json.Marshal(out)
				if err != nil {
					return "", err
				}
				return clip(string(b)), nil
			}}
	}

	return []llm.Tool{
		tool("classifier_verdicts",
			"ASH's stage #2 verdicts for this problem: each classifier's label (its strongest modifier per group), "+
				"confidence and, with detail, every modifier degree, the measured value and the statistics behind it. "+
				"Use it to check a verdict the brief mentions or to look for one it does not.",
			`{"type": "object", "properties": {
				"match": {"type": "string", "description": "keep classifiers whose name or title contains this text"},
				"detail": {"type": "boolean", "description": "include degrees, values and statistics"},
				"all": {"type": "boolean", "description": "include classifiers that did not apply or could not be decided"},
				`+attachmentProp+`}}`,
			func(_ context.Context, raw json.RawMessage) (any, error) {
				var in struct {
					Match, Attachment string
					Detail, All       bool
				}
				if err := json.Unmarshal(raw, &in); err != nil {
					return nil, err
				}
				q, err := pick(in.Attachment)
				if err != nil {
					return nil, err
				}
				lock.Lock()
				defer lock.Unlock()
				match := strings.ToLower(in.Match)
				out := classifiersOut{Total: len(q.results), Classifiers: []verdictOut{}}
				for _, r := range q.results {
					if !in.All && (!r.Applicable || r.Unknown) {
						continue
					}
					if match != "" && !strings.Contains(strings.ToLower(r.Name+" "+r.Title), match) {
						continue
					}
					v := verdictOut{Name: r.Name, Title: r.Title, Label: r.Label(), Confidence: r.Confidence, Reason: r.Reason}
					if in.Detail {
						v.Groups = r.Groups
					}
					out.Classifiers = append(out.Classifiers, v)
				}
				return out, nil
			}),

		tool("feature",
			"Stage #1 data for this problem: resolve a feature selector -- a name, optionally with an accessor "+
				"(.avg, .p95, .max, .delta, .first) or a wildcard -- and return its values, statistics and the series "+
				"as [seconds from the start, value]. Cumulative counters are returned as per-second rates.",
			`{"type": "object", "required": ["select"], "properties": {
				"select": {"type": "string", "description": "e.g. mysql.status.Threads_running, os.disk.util_pct, mysql.replication.seconds_behind.max"},
				"max_points": {"type": "integer", "description": "thin each series to about this many points (default 60)"},
				`+attachmentProp+`}}`,
			func(_ context.Context, raw json.RawMessage) (any, error) {
				var in struct {
					Select     string
					MaxPoints  int `json:"max_points"`
					Attachment string
				}
				if err := json.Unmarshal(raw, &in); err != nil {
					return nil, err
				}
				if in.MaxPoints <= 0 {
					in.MaxPoints = 60
				}
				q, err := pick(in.Attachment)
				if err != nil {
					return nil, err
				}
				lock.Lock()
				defer lock.Unlock()
				total, vals, err := featureValues(q.res, in.Select, in.MaxPoints)
				if err != nil {
					return nil, err
				}
				return featureOut{in.Select, total, vals}, nil
			}),

		tool("explain_cluster",
			"Why a cluster matched -- or did not: each member, how strongly it held and how much it counted, the "+
				"value its classifier judged, and the stretches of the capture in which the condition held. "+
				"Works for any cluster, matched or not.",
			`{"type": "object", "required": ["cluster"], "properties": {
				"cluster": {"type": "string", "description": "e.g. cluster.replica_lag_commit_order"}}}`,
			func(_ context.Context, raw json.RawMessage) (any, error) {
				var in struct{ Cluster string }
				if err := json.Unmarshal(raw, &in); err != nil {
					return nil, err
				}
				if !strings.HasPrefix(in.Cluster, "cluster.") {
					in.Cluster = "cluster." + in.Cluster
				}
				lock.Lock()
				defer lock.Unlock()
				x, err := p.explainCluster(in.Cluster)
				if err != nil {
					return nil, err
				}
				return x.Text(), nil
			}),

		tool("search_rules",
			"Search ASH's rule catalogue -- features, classifiers, clusters and obvious actions -- by name, title, "+
				"doc or tag. Use it to find the feature or classifier that measures something.",
			`{"type": "object", "properties": {
				"query": {"type": "string"},
				"kind": {"type": "string", "description": "feature, classifier, cluster or action; empty searches all"},
				"limit": {"type": "integer"}}}`,
			func(ctx context.Context, raw json.RawMessage) (any, error) {
				var in searchIn
				if err := json.Unmarshal(raw, &in); err != nil {
					return nil, err
				}
				_, out, err := s.toolSearch(ctx, nil, in)
				return out, err
			}),

		tool("describe_rule",
			"The full definition of one feature, classifier, cluster or action: what it reads, its bands or "+
				"members, and its documentation.",
			`{"type": "object", "required": ["name"], "properties": {
				"name": {"type": "string"},
				"kind": {"type": "string", "description": "needed only when a name is used by more than one kind"}}}`,
			func(ctx context.Context, raw json.RawMessage) (any, error) {
				var in describeIn
				if err := json.Unmarshal(raw, &in); err != nil {
					return nil, err
				}
				res, _, err := s.toolDescribe(ctx, nil, in)
				if err != nil {
					return nil, err
				}
				return toolText(res), nil
			}),
	}
}

func clip(s string) string {
	if len(s) <= maxToolOutput {
		return s
	}
	return s[:maxToolOutput] + fmt.Sprintf("\n… cut at %d of %d bytes; narrow the request", maxToolOutput, len(s))
}

// toolText is the text of an MCP tool result.
func toolText(res *mcp.CallToolResult) string {
	if res == nil {
		return ""
	}
	var b strings.Builder
	for _, c := range res.Content {
		if t, ok := c.(*mcp.TextContent); ok {
			b.WriteString(t.Text)
		}
	}
	return b.String()
}
