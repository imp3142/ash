package extract

import (
	"fmt"
	"regexp"
	"strings"

	"ash/internal/feature"
	"ash/internal/lockdump"
	"ash/internal/queries"
	"ash/internal/sessions"
	"ash/internal/slowlog"
)

var knownKinds = map[string]bool{
	"kv": true, "ts_kv": true, "columnar": true, "boxtable": true,
	"record": true, "regex": true, "section_kv": true, "file_state": true,
	"expr": true, "vm": true, "sessions": true, "lockdump": true, "slowlog": true, "queries": true,
}

var refRe = regexp.MustCompile(`\{([^}]+)\}`)

// Validate checks the rule packs for the mistakes that are easy to make when
// hand-writing rules: unknown kinds, uncompilable regexes, expressions that
// reference features nobody declares, missing files or keys.
func Validate(reg *feature.Registry) []string {
	var out []string
	bad := func(r *feature.Rule, f string, a ...any) {
		out = append(out, fmt.Sprintf("%s [%s]: %s", r.Name, r.Pack, fmt.Sprintf(f, a...)))
	}
	var check func(r *feature.Rule, s *feature.Source)
	check = func(r *feature.Rule, s *feature.Source) {
		if !knownKinds[s.Kind] {
			bad(r, "unknown source kind %q", s.Kind)
			return
		}
		if s.Kind == "expr" {
			if strings.TrimSpace(s.Expr) == "" {
				bad(r, "expr rule with an empty expression")
			}
			for _, m := range refRe.FindAllStringSubmatch(s.Expr, -1) {
				ref := strings.TrimSpace(m[1])
				base := ref
				if i := strings.Index(base, "{"); i >= 0 {
					base = base[:i]
				}
				if !refResolves(reg, base) {
					bad(r, "expression references unknown feature %q", ref)
				}
			}
			return
		}
		if s.File == "" && s.Kind != "vm" {
			bad(r, "kind %q needs a \"file\"", s.Kind)
		}
		if s.RegionUntil != "" && s.RegionFrom == "" {
			bad(r, "region_until without region_from: the region has no start")
		}
		for name, pat := range map[string]string{
			"pattern": s.Pattern, "require": s.Require, "skip": s.Skip,
			"section": s.Section, "sample_delim": s.SampleDelim, "block": s.Block,
			"region_from": s.RegionFrom, "region_until": s.RegionUntil,
			"true_match": s.TrueMatch,
		} {
			if pat == "" {
				return
			}
			if _, err := regexp.Compile(pat); err != nil {
				bad(r, "%s: %v", name, err)
			}
		}
		switch s.Kind {
		case "kv", "ts_kv", "boxtable":
			if s.Key == "" {
				bad(r, "kind %q needs a \"key\"", s.Kind)
			}
		case "regex":
			if s.Pattern == "" {
				bad(r, "kind regex needs a \"pattern\"")
			}
			switch s.Mode {
			case "", "first", "last", "count", "series", "bool", "all", "sum", "max", "min", "avg", "age":
			default:
				bad(r, "kind regex has no mode %q", s.Mode)
			}
			switch s.Mode {
			case "sum", "max", "min", "avg":
				if s.Group == 0 {
					bad(r, "mode %q reduces a captured number, so it needs a capture group", s.Mode)
				}
			case "age":
				if s.Group == 0 {
					bad(r, "mode \"age\" parses a captured timestamp, so it needs a capture group")
				}
			}
		case "slowlog":
			if _, ok := slowlog.Keys[s.Key]; !ok {
				bad(r, "kind slowlog has no measure %q", s.Key)
			}
		case "lockdump":
			if _, ok := lockdump.Keys[s.Key]; !ok {
				bad(r, "kind lockdump has no measure %q", s.Key)
			}
			if s.File == "" {
				bad(r, "kind lockdump needs a \"file\" naming the log or status capture to read")
			}
		case "queries":
			if _, ok := queries.Keys[s.Key]; !ok {
				bad(r, "kind queries has no measure %q", s.Key)
			}
		case "sessions":
			if _, ok := sessions.Keys[s.Key]; !ok {
				bad(r, "kind sessions has no measure %q", s.Key)
			}
		case "record":
			switch s.Agg {
			case "", "count", "sum", "max", "min", "avg", "first", "last", "distinct", "values", "any",
				"age_max", "age_min", "age_avg", "age_sum":
			default:
				bad(r, "kind record has no aggregate %q", s.Agg)
			}
			if strings.HasPrefix(s.Agg, "age_") && s.AggField == "" {
				bad(r, "aggregate %q needs an \"agg_field\" naming a timestamp column", s.Agg)
			}
			for _, w := range s.Where {
				switch w.Op {
				case "eq", "ne", "re", "nre", "gt", "ge", "lt", "le", "present", "absent":
				default:
					bad(r, "where clause on %q has unknown op %q", w.Field, w.Op)
				}
				if w.Op == "re" || w.Op == "nre" {
					if _, err := regexp.Compile(w.Value); err != nil {
						bad(r, "where clause on %q: %v", w.Field, err)
					}
				}
			}
		case "columnar":
			if s.RowKey != "" && s.RowKeyField == nil {
				bad(r, "row_key given without row_key_field")
			}
		case "section_kv":
			if s.Label == "" {
				bad(r, "kind section_kv needs a \"label\"")
			}
		}
		if s.Kind == "vm" {
			if s.Metric == "" {
				bad(r, "kind vm needs a \"metric\"")
			}
			for k, v := range s.Labels {
				if _, err := regexp.Compile("^(?:" + v + ")$"); err != nil {
					bad(r, "label %q: %v", k, err)
				}
			}
			switch s.Agg {
			case "", "sum", "avg", "max", "min", "count":
			default:
				bad(r, "kind vm has no aggregate %q", s.Agg)
			}
			if s.Per != nil {
				if s.Per.Kind != "vm" {
					bad(r, "per must be a vm source, not %q", s.Per.Kind)
				} else {
					check(r, s.Per)
				}
			}
		}
	}
	for _, r := range reg.Rules() {
		check(r, &r.Source)
		for i := range r.Sources {
			check(r, &r.Sources[i])
		}
		if r.Type == feature.TypeEnum && r.Enum != nil && r.Enum.Name == "" {
			bad(r, "enum feature without an enum name")
		}
	}
	return out
}

// refResolves accepts a plain feature name or a name with a reducer suffix.
// The reducer vocabulary lives in the derive package, so validation only
// checks that some prefix of the reference is a declared feature.
func refResolves(reg *feature.Registry, ref string) bool {
	cand := ref
	for {
		if _, ok := reg.Get(cand); ok {
			return true
		}
		i := strings.LastIndex(cand, ".")
		if i < 0 {
			return false
		}
		cand = cand[:i]
	}
}
