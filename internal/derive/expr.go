package derive

import (
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"
	"unicode"

	"ash/internal/extract"
	"ash/internal/feature"
	"ash/internal/parse"
)

// trunc shortens a value for an error message.
func trunc(s string) string {
	s = strings.ReplaceAll(s, "\n", " ")
	if len(s) > 40 {
		return s[:40] + "..."
	}
	return s
}

// The expression language backs `"kind": "expr"` rules -- the layer where
// Percona Support's condensed knowledge lives: ratios, derivatives, moving
// relationships and correlations between two signals.
//
//	{mysql.status.Innodb_buffer_pool_reads.rate} / max(1, {mysql.status.Innodb_buffer_pool_read_requests.rate})
//	corr({os.cpu.iowait_pct}, {os.disk.util_pct{nvme0n1}})
//	slope({mysql.status.Threads_running})
//
// References are written {feature.selector} and may carry an instance and an
// accessor, exactly like a command-line selector. Arithmetic between two
// series is element-wise on the sample index, so a rule can build a derived
// series and then reduce it.

// Val is an expression value: either a scalar or a series.
type Val struct {
	Num      float64
	Points   []feature.Point
	IsSeries bool
	Missing  bool
	Note     string
	// Exists marks a value that is missing as a number but present in the
	// capture: an enum or string such as query_cache_type = OFF. It cannot
	// take part in arithmetic, but defined() is true for it.
	Exists bool
}

func scalar(f float64) Val { return Val{Num: f} }

// Scalar builds a scalar expression value. Exported for the classify package,
// which passes a group's reduced metric into an expression as {x}.
func Scalar(f float64) Val { return scalar(f) }

// Series builds a series expression value.
func Series(p []feature.Point) Val { return series(p) }

// ScalarOr collapses a value to a scalar, reducing a series with acc.
func (v Val) ScalarOr(interval float64, acc string) (float64, error) {
	return v.scalarOr(interval, acc)
}

func series(p []feature.Point) Val { return Val{Points: p, IsSeries: true} }

func (v Val) scalarOr(interval float64, acc string) (float64, error) {
	if v.Missing {
		return 0, fmt.Errorf("missing operand: %s", v.Note)
	}
	if !v.IsSeries {
		return v.Num, nil
	}
	return Apply(v.Points, acc, interval)
}

// Install wires the expression evaluator into an extraction engine.
func Install(e *extract.Engine) *Resolver {
	r := NewResolver(e)
	e.ExprEval = func(_ *extract.Engine, rule *feature.Rule) (*feature.Value, error) {
		return r.EvalRule(rule)
	}
	return r
}

// EvalRule evaluates an expr rule into a typed value.
func (r *Resolver) EvalRule(rule *feature.Rule) (*feature.Value, error) {
	out := &feature.Value{Name: rule.Name, Type: rule.Type, Unit: rule.Unit, Enum: rule.Enum, Source: "expr"}
	v, err := r.Eval(rule.Source.Expr)
	if err != nil {
		out.Missing, out.Note = true, err.Error()
		return out, nil
	}
	if v.Missing {
		out.Missing, out.Note = true, v.Note
		return out, nil
	}
	scale := rule.Source.Scale
	if scale == 0 {
		scale = 1
	}
	switch rule.Type {
	case feature.TypeSeries:
		if !v.IsSeries {
			out.Points = []feature.Point{{I: 0, V: v.Num*scale + rule.Source.Offset}}
			out.Note = "expression yielded a scalar"
			return out, nil
		}
		pts := make([]feature.Point, len(v.Points))
		for i, p := range v.Points {
			p.V = p.V*scale + rule.Source.Offset
			pts[i] = p
		}
		out.Points = pts
	case feature.TypeNumeric:
		f, err := v.scalarOr(r.Interval, "avg")
		if err != nil {
			out.Missing, out.Note = true, err.Error()
			return out, nil
		}
		if v.IsSeries {
			out.Note = "series reduced with avg"
		}
		out.Num = f*scale + rule.Source.Offset
	case feature.TypeBool:
		if v.IsSeries {
			for _, p := range v.Points {
				if p.V != 0 {
					out.Bool = true
					break
				}
			}
			out.Note = "true when any sample is non-zero"
			return out, nil
		}
		out.Bool = v.Num != 0
	default:
		return nil, fmt.Errorf("%s: expr rules must be numeric, bool or timeseries (got %s)", rule.Name, rule.Type)
	}
	return out, nil
}

// Eval parses and evaluates one expression.
func (r *Resolver) Eval(src string) (Val, error) { return r.EvalWith(src, nil) }

// EvalWith evaluates an expression with extra named values in scope, written
// as ordinary references. Classifiers use it to expose their own metric as
// {m}, so a band or a rule can be written against the metric without naming
// the features it came from.
//
// A reference beginning with "@" is delegated to the ClassifierRef hook, which
// the classify package installs to resolve {@other.classifier.modifier} into a
// membership degree. Keeping it a hook means the expression language does not
// need to know that classifiers exist.
func (r *Resolver) EvalWith(src string, vars map[string]Val) (Val, error) {
	p := &parser{src: src, r: r, vars: vars}
	p.next()
	v, err := p.parseExpr()
	if err != nil {
		return Val{}, err
	}
	if p.tok.kind != tokEOF {
		return Val{}, fmt.Errorf("unexpected %q at offset %d", p.tok.text, p.tok.pos)
	}
	return v, nil
}

// ---------------------------------------------------------------------------
// lexer
// ---------------------------------------------------------------------------

type tokKind int

const (
	tokEOF tokKind = iota
	tokNum
	tokIdent
	tokRef
	tokOp
	tokLParen
	tokRParen
	tokComma
)

type token struct {
	kind tokKind
	text string
	num  float64
	pos  int
}

type parser struct {
	src  string
	i    int
	tok  token
	r    *Resolver
	vars map[string]Val
}

func (p *parser) errf(f string, a ...any) error { return fmt.Errorf(f, a...) }

func (p *parser) next() {
	for p.i < len(p.src) && (p.src[p.i] == ' ' || p.src[p.i] == '\t' || p.src[p.i] == '\n') {
		p.i++
	}
	if p.i >= len(p.src) {
		p.tok = token{kind: tokEOF, pos: p.i}
		return
	}
	start := p.i
	c := p.src[p.i]
	switch {
	case c == '{':
		// Braces nest: a reference may carry an instance, as in
		// {os.disk.util_pct{nvme0n1}.p95}.
		depth, j := 0, p.i
		for ; j < len(p.src); j++ {
			if p.src[j] == '{' {
				depth++
			} else if p.src[j] == '}' {
				depth--
				if depth == 0 {
					break
				}
			}
		}
		if depth != 0 {
			p.tok = token{kind: tokEOF, pos: start}
			return
		}
		text := p.src[p.i+1 : j]
		p.i = j + 1
		p.tok = token{kind: tokRef, text: strings.TrimSpace(text), pos: start}
	case c == '(':
		p.i++
		p.tok = token{kind: tokLParen, text: "(", pos: start}
	case c == ')':
		p.i++
		p.tok = token{kind: tokRParen, text: ")", pos: start}
	case c == ',':
		p.i++
		p.tok = token{kind: tokComma, text: ",", pos: start}
	case c >= '0' && c <= '9' || c == '.':
		j := p.i
		for j < len(p.src) && (p.src[j] == '.' || p.src[j] == 'e' || p.src[j] == 'E' ||
			(p.src[j] >= '0' && p.src[j] <= '9') ||
			((p.src[j] == '+' || p.src[j] == '-') && j > p.i && (p.src[j-1] == 'e' || p.src[j-1] == 'E'))) {
			j++
		}
		f, err := strconv.ParseFloat(p.src[p.i:j], 64)
		if err != nil {
			f = math.NaN()
		}
		p.i = j
		p.tok = token{kind: tokNum, num: f, text: p.src[start:j], pos: start}
	case unicode.IsLetter(rune(c)) || c == '_':
		j := p.i
		for j < len(p.src) && (unicode.IsLetter(rune(p.src[j])) || unicode.IsDigit(rune(p.src[j])) || p.src[j] == '_') {
			j++
		}
		p.i = j
		p.tok = token{kind: tokIdent, text: p.src[start:j], pos: start}
	default:
		for _, op := range []string{"<=", ">=", "==", "!=", "&&", "||"} {
			if strings.HasPrefix(p.src[p.i:], op) {
				p.i += 2
				p.tok = token{kind: tokOp, text: op, pos: start}
				return
			}
		}
		p.i++
		p.tok = token{kind: tokOp, text: string(c), pos: start}
	}
}

// ---------------------------------------------------------------------------
// parser / evaluator (precedence climbing)
// ---------------------------------------------------------------------------

func (p *parser) parseExpr() (Val, error) { return p.parseBin(0) }

var precedence = map[string]int{
	"||": 1, "&&": 2,
	"<": 3, ">": 3, "<=": 3, ">=": 3, "==": 3, "!=": 3,
	"+": 4, "-": 4,
	"*": 5, "/": 5, "%": 5,
}

func (p *parser) parseBin(minPrec int) (Val, error) {
	lhs, err := p.parseUnary()
	if err != nil {
		return Val{}, err
	}
	for p.tok.kind == tokOp {
		op := p.tok.text
		prec, ok := precedence[op]
		if !ok || prec < minPrec {
			break
		}
		p.next()
		rhs, err := p.parseBin(prec + 1)
		if err != nil {
			return Val{}, err
		}
		lhs, err = binop(op, lhs, rhs)
		if err != nil {
			return Val{}, err
		}
	}
	return lhs, nil
}

func (p *parser) parseUnary() (Val, error) {
	if p.tok.kind == tokOp && (p.tok.text == "-" || p.tok.text == "!") {
		op := p.tok.text
		p.next()
		v, err := p.parseUnary()
		if err != nil {
			return Val{}, err
		}
		if v.Missing {
			return v, nil
		}
		f := func(x float64) float64 {
			if op == "-" {
				return -x
			}
			if x == 0 {
				return 1
			}
			return 0
		}
		if v.IsSeries {
			return series(mapPoints(v.Points, f)), nil
		}
		return scalar(f(v.Num)), nil
	}
	return p.parsePrimary()
}

func (p *parser) parsePrimary() (Val, error) {
	switch p.tok.kind {
	case tokNum:
		v := scalar(p.tok.num)
		p.next()
		return v, nil
	case tokRef:
		sel := p.tok.text
		p.next()
		if v, ok := p.vars[sel]; ok {
			return v, nil
		}
		if strings.HasPrefix(sel, "@") {
			if p.r.ClassifierRef == nil {
				return Val{Missing: true, Note: "classifier references are not available here"}, nil
			}
			v, err := p.r.ClassifierRef(strings.TrimPrefix(sel, "@"))
			if err != nil {
				return Val{Missing: true, Note: err.Error()}, nil
			}
			return v, nil
		}
		return p.r.refValue(sel)
	case tokLParen:
		p.next()
		v, err := p.parseExpr()
		if err != nil {
			return Val{}, err
		}
		if p.tok.kind != tokRParen {
			return Val{}, p.errf("expected ) at offset %d", p.tok.pos)
		}
		p.next()
		return v, nil
	case tokIdent:
		name := strings.ToLower(p.tok.text)
		p.next()
		if p.tok.kind != tokLParen {
			return Val{}, p.errf("expected ( after %s", name)
		}
		p.next()
		var args []Val
		if p.tok.kind != tokRParen {
			for {
				a, err := p.parseExpr()
				if err != nil {
					return Val{}, err
				}
				args = append(args, a)
				if p.tok.kind != tokComma {
					break
				}
				p.next()
			}
		}
		if p.tok.kind != tokRParen {
			return Val{}, p.errf("expected ) closing %s(", name)
		}
		p.next()
		return p.r.call(name, args)
	}
	return Val{}, p.errf("unexpected token %q at offset %d", p.tok.text, p.tok.pos)
}

// refValue resolves a {selector}. Instanced features with no instance given
// collapse into one pooled series.
func (r *Resolver) refValue(sel string) (Val, error) {
	vals, err := r.Resolve(sel)
	if err != nil {
		return Val{Missing: true, Note: err.Error()}, nil
	}
	if len(vals) == 1 {
		v := vals[0]
		if v.Missing {
			return Val{Missing: true, Note: v.Name + ": " + v.Note}, nil
		}
		switch v.Type {
		case feature.TypeSeries:
			return series(v.Points), nil
		case feature.TypeNumeric:
			return scalar(v.Num), nil
		case feature.TypeBool:
			if v.Bool {
				return scalar(1), nil
			}
			return scalar(0), nil
		case feature.TypeEnum, feature.TypeString:
			// A numeric-valued enum or string is usable as a number:
			// innodb_flush_log_at_trx_commit is declared as an enum over
			// {0,1,2} because the domain is worth knowing, and it still has
			// to be comparable.
			if v.Enum != nil && v.Enum.Multi {
				return Val{Missing: true, Exists: true, Note: v.Name + ": a set-valued enum has no numeric value"}, nil
			}
			f, err := parse.Number(v.Str)
			if err != nil {
				return Val{Missing: true, Exists: true, Note: fmt.Sprintf("%s: %s value %q is not numeric", v.Name, v.Type, trunc(v.Str))}, nil
			}
			return scalar(f), nil
		default:
			return Val{Missing: true, Note: v.Name + ": " + string(v.Type) + " is not usable in an expression"}, nil
		}
	}
	pts := Pool(vals)
	if len(pts) == 0 {
		return Val{Missing: true, Note: sel + ": no values"}, nil
	}
	return series(pts), nil
}

func mapPoints(pts []feature.Point, f func(float64) float64) []feature.Point {
	out := make([]feature.Point, len(pts))
	for i, p := range pts {
		p.V = f(p.V)
		out[i] = p
	}
	return out
}

func binop(op string, a, b Val) (Val, error) {
	if a.Missing {
		return a, nil
	}
	if b.Missing {
		return b, nil
	}
	f := func(x, y float64) float64 {
		switch op {
		case "+":
			return x + y
		case "-":
			return x - y
		case "*":
			return x * y
		case "/":
			if y == 0 {
				return math.NaN()
			}
			return x / y
		case "%":
			if y == 0 {
				return math.NaN()
			}
			return math.Mod(x, y)
		case "<":
			return b2f(x < y)
		case ">":
			return b2f(x > y)
		case "<=":
			return b2f(x <= y)
		case ">=":
			return b2f(x >= y)
		case "==":
			return b2f(x == y)
		case "!=":
			return b2f(x != y)
		case "&&":
			return b2f(x != 0 && y != 0)
		case "||":
			return b2f(x != 0 || y != 0)
		}
		return math.NaN()
	}
	switch {
	case !a.IsSeries && !b.IsSeries:
		return scalar(f(a.Num, b.Num)), nil
	case a.IsSeries && !b.IsSeries:
		return series(mapPoints(a.Points, func(x float64) float64 { return f(x, b.Num) })), nil
	case !a.IsSeries && b.IsSeries:
		return series(mapPoints(b.Points, func(y float64) float64 { return f(a.Num, y) })), nil
	default:
		return series(zip(a.Points, b.Points, f)), nil
	}
}

func b2f(b bool) float64 {
	if b {
		return 1
	}
	return 0
}

// zip combines two series element-wise on sample index, falling back to
// positional pairing when the index bases differ but the lengths match.
func zip(a, b []feature.Point, f func(x, y float64) float64) []feature.Point {
	if pairs, ok := pairByTime(a, b); ok {
		out := make([]feature.Point, len(pairs))
		for i, pr := range pairs {
			out[i] = feature.Point{I: pr.at.I, T: pr.at.T, V: f(pr.a, pr.b)}
		}
		return out
	}
	idx := make(map[int]feature.Point, len(b))
	for _, p := range b {
		idx[p.I] = p
	}
	var out []feature.Point
	for _, p := range a {
		if q, ok := idx[p.I]; ok {
			out = append(out, feature.Point{I: p.I, T: p.T, V: f(p.V, q.V)})
		}
	}
	if len(out) == 0 && len(a) == len(b) {
		for i := range a {
			out = append(out, feature.Point{I: a[i].I, T: a[i].T, V: f(a[i].V, b[i].V)})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].I < out[j].I })
	return out
}

// call dispatches a function. Reducers accept a series and return a scalar;
// the numeric helpers work on both.
func (r *Resolver) call(name string, args []Val) (Val, error) {
	for _, a := range args {
		switch name {
		case "coalesce", "nz", "defined":
		default:
			if a.Missing {
				return a, nil
			}
		}
	}
	need := func(n int) error {
		if len(args) != n {
			return fmt.Errorf("%s() takes %d argument(s), got %d", name, n, len(args))
		}
		return nil
	}
	switch name {
	case "avg", "mean", "min", "max", "sum", "first", "last", "count", "median",
		"stddev", "variance", "range", "cv", "delta", "rate", "slope", "d_max",
		"d_min", "nonzero_ratio", "zero_ratio", "span_s", "integral",
		"shards", "coverage", "shard_hit", "shard_cv", "longest_run":
		if len(args) == 1 {
			if !args[0].IsSeries {
				return args[0], nil // reducing a scalar is the scalar
			}
			f, err := Apply(args[0].Points, name, r.Interval)
			if err != nil {
				return Val{Missing: true, Note: err.Error()}, nil
			}
			return scalar(f), nil
		}
		// Multi-argument min/max/sum/avg over scalars.
		var vals []float64
		for _, a := range args {
			f, err := a.scalarOr(r.Interval, "avg")
			if err != nil {
				return Val{Missing: true, Note: err.Error()}, nil
			}
			vals = append(vals, f)
		}
		switch name {
		case "min":
			return scalar(minOf(vals)), nil
		case "max":
			return scalar(maxOf(vals)), nil
		case "sum":
			return scalar(sum(vals)), nil
		case "avg", "mean":
			return scalar(mean(vals)), nil
		}
		return Val{}, fmt.Errorf("%s() takes 1 series argument", name)
	case "p", "percentile":
		if err := need(2); err != nil {
			return Val{}, err
		}
		if !args[0].IsSeries {
			return args[0], nil
		}
		return scalar(percentile(pointVals(args[0].Points), args[1].Num)), nil
	case "emax", "emin", "esum", "emean":
		// Element-wise reduction across the instances of a feature: one point
		// per sample index, reduced over whatever devices, cores or mount
		// points contributed to it. {os.disk.util_pct} pooled gives every
		// device's samples in one bag; emax() turns that into "the worst
		// device at each moment", which is what a shape or trend algorithm
		// needs to look at.
		if err := need(1); err != nil {
			return Val{}, err
		}
		if !args[0].IsSeries {
			return args[0], nil
		}
		return series(elementwise(args[0].Points, name)), nil
	case "diff", "per_s":
		if err := need(1); err != nil {
			return Val{}, err
		}
		if !args[0].IsSeries {
			return Val{Missing: true, Note: "diff() needs a series"}, nil
		}
		d := Diff(args[0].Points, r.Interval)
		if len(d) == 0 {
			return Val{Missing: true, Note: "series too short to differentiate"}, nil
		}
		return series(d), nil
	case "within":
		// The most a series adds up to in any stretch of the given length:
		// within(events, 600) is "the most events in any ten minutes". A
		// count over the whole capture grows with the capture, so seven
		// events in a minute and seven in a day and a half read alike; the
		// densest stretch reads the same at any length.
		if err := need(2); err != nil {
			return Val{}, err
		}
		if !args[0].IsSeries {
			return args[0], nil
		}
		w, err := args[1].scalarOr(r.Interval, "avg")
		if err != nil || w <= 0 {
			return Val{Missing: true, Note: "within() needs a positive length in seconds"}, nil
		}
		return scalar(Within(args[0].Points, w, r.Interval)), nil
	case "corr":
		if err := need(2); err != nil {
			return Val{}, err
		}
		if !args[0].IsSeries || !args[1].IsSeries {
			return Val{Missing: true, Note: "corr() needs two series"}, nil
		}
		c, err := Corr(args[0].Points, args[1].Points)
		if err != nil {
			return Val{Missing: true, Note: err.Error()}, nil
		}
		return scalar(c), nil
	case "cov":
		if err := need(2); err != nil {
			return Val{}, err
		}
		if !args[0].IsSeries || !args[1].IsSeries {
			return Val{Missing: true, Note: "cov() needs two series"}, nil
		}
		c, err := Cov(args[0].Points, args[1].Points)
		if err != nil {
			return Val{Missing: true, Note: err.Error()}, nil
		}
		return scalar(c), nil
	case "abs", "sqrt", "ln", "log10", "round", "floor", "ceil", "sign":
		if err := need(1); err != nil {
			return Val{}, err
		}
		f := func(x float64) float64 {
			switch name {
			case "abs":
				return math.Abs(x)
			case "sqrt":
				return math.Sqrt(x)
			case "ln":
				return math.Log(x)
			case "log10":
				return math.Log10(x)
			case "round":
				return math.Round(x)
			case "floor":
				return math.Floor(x)
			case "ceil":
				return math.Ceil(x)
			case "sign":
				if x > 0 {
					return 1
				} else if x < 0 {
					return -1
				}
				return 0
			}
			return math.NaN()
		}
		if args[0].IsSeries {
			return series(mapPoints(args[0].Points, f)), nil
		}
		return scalar(f(args[0].Num)), nil
	case "pow":
		if err := need(2); err != nil {
			return Val{}, err
		}
		return scalar(math.Pow(args[0].Num, args[1].Num)), nil
	case "div":
		// Safe division: div(a, b, fallback)
		if len(args) < 2 {
			return Val{}, fmt.Errorf("div() takes 2 or 3 arguments")
		}
		fb := math.NaN()
		if len(args) == 3 {
			fb = args[2].Num
		}
		f := func(x, y float64) float64 {
			if y == 0 {
				return fb
			}
			return x / y
		}
		return binop2(args[0], args[1], f)
	case "if":
		if err := need(3); err != nil {
			return Val{}, err
		}
		c, err := args[0].scalarOr(r.Interval, "max")
		if err != nil {
			return Val{Missing: true, Note: err.Error()}, nil
		}
		if c != 0 {
			return args[1], nil
		}
		return args[2], nil
	case "coalesce":
		for _, a := range args {
			if !a.Missing {
				return a, nil
			}
		}
		return Val{Missing: true, Note: "all operands missing"}, nil
	case "nz":
		if err := need(1); err != nil {
			return Val{}, err
		}
		if args[0].Missing {
			return scalar(0), nil
		}
		return args[0], nil
	case "defined":
		if err := need(1); err != nil {
			return Val{}, err
		}
		return scalar(b2f(!args[0].Missing || args[0].Exists)), nil
	case "fnot", "not":
		// Fuzzy complement, 1 - x, as opposed to the crisp "!" operator.
		if err := need(1); err != nil {
			return Val{}, err
		}
		f := func(x float64) float64 { return 1 - math.Min(1, math.Max(0, x)) }
		if args[0].IsSeries {
			return series(mapPoints(args[0].Points, f)), nil
		}
		return scalar(f(args[0].Num)), nil
	case "probor", "fuzzy_or_sum":
		// Probabilistic t-conorm: a + b - ab, folded over the arguments.
		if len(args) < 1 {
			return Val{}, fmt.Errorf("probor() needs at least one argument")
		}
		acc := 0.0
		for _, a := range args {
			x, err := a.scalarOr(r.Interval, "max")
			if err != nil {
				return Val{Missing: true, Note: err.Error()}, nil
			}
			x = math.Min(1, math.Max(0, x))
			acc = acc + x - acc*x
		}
		return scalar(acc), nil
	case "ramp":
		// ramp(x, a, b): 0 below a, 1 above b, linear between. The building
		// block every band shape is made of, exposed for hand-written rules.
		if err := need(3); err != nil {
			return Val{}, err
		}
		x, err := args[0].scalarOr(r.Interval, "avg")
		if err != nil {
			return Val{Missing: true, Note: err.Error()}, nil
		}
		return scalar(Ramp(x, args[1].Num, args[2].Num)), nil
	case "clamp":
		if err := need(3); err != nil {
			return Val{}, err
		}
		lo, hi := args[1].Num, args[2].Num
		f := func(x float64) float64 { return math.Min(hi, math.Max(lo, x)) }
		if args[0].IsSeries {
			return series(mapPoints(args[0].Points, f)), nil
		}
		return scalar(f(args[0].Num)), nil
	}
	return Val{}, fmt.Errorf("unknown function %s()", name)
}

func binop2(a, b Val, f func(x, y float64) float64) (Val, error) {
	switch {
	case !a.IsSeries && !b.IsSeries:
		return scalar(f(a.Num, b.Num)), nil
	case a.IsSeries && !b.IsSeries:
		return series(mapPoints(a.Points, func(x float64) float64 { return f(x, b.Num) })), nil
	case !a.IsSeries && b.IsSeries:
		return series(mapPoints(b.Points, func(y float64) float64 { return f(a.Num, y) })), nil
	default:
		return series(zip(a.Points, b.Points, f)), nil
	}
}

// elementwise groups points by sample index and reduces each group.
func elementwise(pts []feature.Point, how string) []feature.Point {
	type acc struct {
		p     feature.Point
		v     float64
		n     int
		first bool
	}
	byIdx := map[int]*acc{}
	var order []int
	for _, p := range pts {
		a, ok := byIdx[p.I]
		if !ok {
			a = &acc{p: p, v: p.V, n: 1, first: true}
			byIdx[p.I] = a
			order = append(order, p.I)
			continue
		}
		a.n++
		switch how {
		case "emax":
			if p.V > a.v {
				a.v = p.V
			}
		case "emin":
			if p.V < a.v {
				a.v = p.V
			}
		default: // esum, emean
			a.v += p.V
		}
		if a.p.T.IsZero() && !p.T.IsZero() {
			a.p.T = p.T
		}
	}
	sort.Ints(order)
	out := make([]feature.Point, 0, len(order))
	for _, i := range order {
		a := byIdx[i]
		v := a.v
		if how == "emean" && a.n > 0 {
			v /= float64(a.n)
		}
		out = append(out, feature.Point{I: i, T: a.p.T, V: v})
	}
	return out
}

func pointVals(pts []feature.Point) []float64 {
	out := make([]float64, len(pts))
	for i, p := range pts {
		out[i] = p.V
	}
	return out
}
