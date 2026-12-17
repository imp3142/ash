// Package feature defines the ASH feature model: the five feature types, the
// rule (extraction recipe) schema that is stored as JSON under features/, and
// the registry used to look rules up.
package feature

import (
	"encoding/json"
	"fmt"
	"math"
	"sort"
	"strings"
	"time"
)

// Type is one of the five ASH feature types.
type Type string

const (
	TypeBool    Type = "bool"       // 1. boolean
	TypeSeries  Type = "timeseries" // 2. time-series
	TypeNumeric Type = "numeric"    // 3. numeric
	TypeString  Type = "string"     // 4. string
	TypeEnum    Type = "enum"       // 5. enum/set = { enum_name, [enum values] }
)

func (t Type) Valid() bool {
	switch t {
	case TypeBool, TypeSeries, TypeNumeric, TypeString, TypeEnum:
		return true
	}
	return false
}

// EnumDef is the declared domain of an enum feature: { enum_name, [values] }.
// Multi marks a set-valued enum (many members observed at once, e.g. the set of
// processlist states seen during the collection).
type EnumDef struct {
	Name   string   `json:"name"`
	Values []string `json:"values,omitempty"`
	Multi  bool     `json:"multi,omitempty"`
	// Open allows values outside the declared domain (they are kept and flagged
	// instead of dropped) -- MySQL adds new enum members between versions.
	Open bool `json:"open,omitempty"`
}

func (e *EnumDef) Allows(v string) bool {
	if e == nil || len(e.Values) == 0 {
		return true
	}
	for _, c := range e.Values {
		if strings.EqualFold(c, v) {
			return true
		}
	}
	return false
}

// Point is one sample of a time-series. T is the wall-clock time when the
// collection recorded it (zero when the source carries no timestamp), I is the
// zero-based sample index, which is always meaningful.
type Point struct {
	T time.Time `json:"t,omitempty"`
	I int       `json:"i"`
	V float64   `json:"v"`
}

// Value is an extracted feature value.
type Value struct {
	Name     string   `json:"name"`
	Type     Type     `json:"type"`
	Instance string   `json:"instance,omitempty"` // e.g. device, mount point, CPU
	Unit     string   `json:"unit,omitempty"`
	Num      float64  `json:"-"`
	Str      string   `json:"-"`
	Bool     bool     `json:"-"`
	Set      []string `json:"-"`
	Enum     *EnumDef `json:"enum,omitempty"`
	Points   []Point  `json:"series,omitempty"`
	Missing  bool     `json:"missing,omitempty"`
	Note     string   `json:"note,omitempty"`
	Source   string   `json:"source,omitempty"` // file the value came from
	// Shown is "rate" when a cumulative counter is presented as its
	// per-second rate rather than its raw value (see derive.Present).
	Shown string `json:"shown,omitempty"`
}

// Key is the fully qualified feature key, including the instance when present.
func (v *Value) Key() string {
	if v.Instance == "" {
		return v.Name
	}
	return v.Name + "{" + v.Instance + "}"
}

// String renders a value for the table/CSV output modes.
func (v *Value) String() string {
	if v.Missing {
		return "-"
	}
	switch v.Type {
	case TypeNumeric:
		return trimFloat(v.Num)
	case TypeBool:
		if v.Bool {
			return "true"
		}
		return "false"
	case TypeString:
		return v.Str
	case TypeEnum:
		if v.Enum != nil && v.Enum.Multi {
			return "{" + strings.Join(v.Set, ",") + "}"
		}
		return v.Str
	case TypeSeries:
		if len(v.Points) == 0 {
			return "[]"
		}
		var sb strings.Builder
		fmt.Fprintf(&sb, "n=%d", len(v.Points))
		lo, hi, sum := math.Inf(1), math.Inf(-1), 0.0
		for _, p := range v.Points {
			lo = math.Min(lo, p.V)
			hi = math.Max(hi, p.V)
			sum += p.V
		}
		fmt.Fprintf(&sb, " avg=%s min=%s max=%s", trimFloat(sum/float64(len(v.Points))), trimFloat(lo), trimFloat(hi))
		return sb.String()
	}
	return ""
}

func trimFloat(f float64) string {
	if math.IsNaN(f) {
		return "NaN"
	}
	if f == math.Trunc(f) && math.Abs(f) < 1e15 {
		return fmt.Sprintf("%.0f", f)
	}
	return strings.TrimRight(strings.TrimRight(fmt.Sprintf("%.4f", f), "0"), ".")
}

// Where is a row filter used by the record-oriented extractors.
type Where struct {
	Field string `json:"field"`
	Op    string `json:"op"` // eq, ne, re, nre, gt, ge, lt, le, present, absent
	Value string `json:"value,omitempty"`
}

// Source is the extraction recipe. One flat struct covers every kind so that
// the JSON rule packs stay readable and diffable; each kind documents the
// subset of fields it honours (see features/SCHEMA.md).
type Source struct {
	Kind string `json:"kind"`
	File string `json:"file,omitempty"` // glob, relative to the collection dir

	// key/value extractors
	Key        string `json:"key,omitempty"`
	Sep        string `json:"sep,omitempty"` // ws (default), tab, "=", ":", netstat
	KeyField   *int   `json:"key_field,omitempty"`
	ValueField *int   `json:"value_field,omitempty"`
	ValueRest  bool   `json:"value_rest,omitempty"`

	// columnar extractors
	RowKeyField *int   `json:"row_key_field,omitempty"`
	RowKey      string `json:"row_key,omitempty"` // literal, or "*" for every row key
	// Instanced controls whether a glob key/row_key splits the result into one
	// value per matched key. "*" instances by default; a narrower glob (used to
	// tolerate wording differences between tool versions, e.g.
	// "active connection* openings") does not.
	Instanced   *bool  `json:"instanced,omitempty"`
	Field       int    `json:"field,omitempty"` // negative counts from the end
	FieldTo     *int   `json:"field_to,omitempty"`
	Reduce      string `json:"reduce,omitempty"` // across fields: sum, max, min, avg
	Agg         string `json:"agg,omitempty"`    // across rows of one sample
	AggField    string `json:"agg_field,omitempty"`
	Time        string `json:"time,omitempty"`         // ts_line, clock, delim, row
	SampleDelim string `json:"sample_delim,omitempty"` // regex, for time=delim
	SkipFirst   bool   `json:"skip_first,omitempty"`   // drop the first sample

	// line filters
	Require string `json:"require,omitempty"`
	Skip    string `json:"skip,omitempty"`
	Section string `json:"section,omitempty"`
	Label   string `json:"label,omitempty"`
	// RegionFrom and RegionUntil bracket the part of a file a rule may read,
	// by matching the lines that open and close it.
	//
	// SHOW ENGINE INNODB STATUS needs this. It prints the retained deadlock
	// before the live transaction list, and InnoDB keeps that deadlock
	// indefinitely -- so a regex over the whole file counts a report from last
	// week as current contention, once per capture. Scoping to the
	// TRANSACTIONS section separates live lock waits from the historical
	// record, and scoping to the deadlock section reads the record deliberately.
	RegionFrom  string `json:"region_from,omitempty"`
	RegionUntil string `json:"region_until,omitempty"`

	// regex extractor
	Pattern string `json:"pattern,omitempty"`
	Group   int    `json:"group,omitempty"`
	Mode    string `json:"mode,omitempty"` // first, last, count, series, bool

	// record (\G vertical) extractor
	Block string  `json:"block,omitempty"`
	Where []Where `json:"where,omitempty"`

	// file_state extractor
	State string `json:"state,omitempty"` // exists, nonempty, lines, bytes

	// expr extractor (ratios, derivatives, correlations -- the ASH layer)
	Expr string `json:"expr,omitempty"`

	// vm extractor: a PMM dump's VictoriaMetrics series. Metric names the
	// series; Labels filter them (label -> anchored regex); InstanceLabel
	// makes one instance per label value (device, cpu, mountpoint); Rate
	// turns each counter into a per-second rate before Agg combines the
	// series of one instance by timestamp; Per divides by another vm
	// source's value at the same instance and timestamp; ValueLabel reads a
	// label as the value, for info-style metrics such as the version. Reduce
	// (shared with columnar) collapses the instances after Per, by timestamp.
	Metric        string            `json:"metric,omitempty"`
	Labels        map[string]string `json:"labels,omitempty"`
	InstanceLabel string            `json:"instance_label,omitempty"`
	ValueLabel    string            `json:"value_label,omitempty"`
	Rate          bool              `json:"rate,omitempty"`
	// RateMax is the most the counter can gain per second, in its own unit
	// before Scale: 1 for a counter of seconds spent (a device cannot be busy
	// for more than a second per second). Some counters are kept lazily --
	// device-mapper's io time stands still and then gains many seconds at
	// once -- and a gain the interval cannot hold is spread back over the
	// stretch in which the counter stood still, which is when it accrued.
	RateMax float64 `json:"rate_max,omitempty"`
	Per     *Source `json:"per,omitempty"`

	// post-processing
	Scale     float64  `json:"scale,omitempty"`
	Offset    float64  `json:"offset,omitempty"`
	TrueMatch string   `json:"true_match,omitempty"`
	TrueSet   []string `json:"true_set,omitempty"`
	Default   *string  `json:"default,omitempty"`
}

// Rule is one declared feature plus its extraction recipe.
type Rule struct {
	Name   string   `json:"name"`
	Type   Type     `json:"type"`
	Unit   string   `json:"unit,omitempty"`
	Doc    string   `json:"doc,omitempty"`
	Tags   []string `json:"tags,omitempty"`
	Enum   *EnumDef `json:"enum,omitempty"`
	Source Source   `json:"source"`
	// Sources are alternatives tried in order when Source yields nothing: the
	// same quantity read from another kind of capture, such as a PMM dump.
	// Whatever reads the feature -- classifiers, clusters, actions -- never
	// knows which source answered.
	Sources []Source `json:"sources,omitempty"`
	// Bulk rules (wildcard keys, thousands of series) are skipped unless the
	// selector names them explicitly.
	Bulk bool `json:"bulk,omitempty"`
	// Counter marks a monotonically increasing raw counter: the interesting
	// signal is its derivative, exposed as <name>.rate.
	Counter bool `json:"counter,omitempty"`

	Pack string `json:"-"`
}

func (r *Rule) HasTag(t string) bool {
	for _, x := range r.Tags {
		if strings.EqualFold(x, t) {
			return true
		}
	}
	return false
}

// Pack is one features/*.json file.
type Pack struct {
	Pack        string  `json:"pack"`
	Description string  `json:"description,omitempty"`
	Features    []*Rule `json:"features"`
}

// Registry holds every loaded rule, keyed by feature name.
type Registry struct {
	byName map[string]*Rule
	order  []*Rule
	Packs  []string
}

func NewRegistry() *Registry {
	return &Registry{byName: map[string]*Rule{}}
}

func (reg *Registry) Add(r *Rule) error {
	if r.Name == "" {
		return fmt.Errorf("rule with empty name in pack %q", r.Pack)
	}
	if !r.Type.Valid() {
		return fmt.Errorf("feature %q: unknown type %q", r.Name, r.Type)
	}
	if r.Type == TypeEnum && r.Enum == nil {
		return fmt.Errorf("feature %q: type enum requires an \"enum\" block", r.Name)
	}
	if prev, dup := reg.byName[r.Name]; dup {
		return fmt.Errorf("feature %q declared twice (packs %q and %q)", r.Name, prev.Pack, r.Pack)
	}
	reg.byName[r.Name] = r
	reg.order = append(reg.order, r)
	return nil
}

func (reg *Registry) Get(name string) (*Rule, bool) {
	r, ok := reg.byName[name]
	return r, ok
}

// Rules returns every rule in declaration order, packs sorted by file name.
func (reg *Registry) Rules() []*Rule { return reg.order }

func (reg *Registry) Len() int { return len(reg.order) }

// LoadPack parses one rule pack and adds its rules to the registry.
func (reg *Registry) LoadPack(name string, data []byte) error {
	var p Pack
	dec := json.NewDecoder(strings.NewReader(string(data)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&p); err != nil {
		return fmt.Errorf("%s: %w", name, err)
	}
	if p.Pack == "" {
		p.Pack = strings.TrimSuffix(name, ".json")
	}
	for _, r := range p.Features {
		r.Pack = p.Pack
		if err := reg.Add(r); err != nil {
			return fmt.Errorf("%s: %w", name, err)
		}
	}
	reg.Packs = append(reg.Packs, p.Pack)
	sort.Strings(reg.Packs)
	return nil
}
