package derive

import (
	"math"
	"testing"
)

// exprScalar evaluates an arithmetic-only expression (no feature references),
// which is enough to cover the parser and the function table.
func exprScalar(t *testing.T, src string) float64 {
	t.Helper()
	r := &Resolver{Interval: 1}
	v, err := r.Eval(src)
	if err != nil {
		t.Fatalf("Eval(%q): %v", src, err)
	}
	if v.Missing {
		t.Fatalf("Eval(%q): missing: %s", src, v.Note)
	}
	if v.IsSeries {
		t.Fatalf("Eval(%q): got a series, want a scalar", src)
	}
	return v.Num
}

func TestExprArithmetic(t *testing.T) {
	for _, c := range []struct {
		src  string
		want float64
	}{
		{"1 + 2 * 3", 7},
		{"(1 + 2) * 3", 9},
		{"10 / 4", 2.5},
		{"100 - 7", 93},
		{"-5 + 1", -4},
		{"2 > 1", 1},
		{"2 < 1", 0},
		{"1 == 1", 1},
		{"1 != 1", 0},
		{"1 && 0", 0},
		{"1 || 0", 1},
		{"!0", 1},
		{"max(1, 5, 3)", 5},
		{"min(1, 5, 3)", 1},
		{"sum(1, 2, 3)", 6},
		{"avg(2, 4)", 3},
		{"abs(-3)", 3},
		{"sqrt(9)", 3},
		{"pow(2, 10)", 1024},
		{"round(2.6)", 3},
		{"clamp(15, 0, 10)", 10},
		{"if(1, 4, 9)", 4},
		{"if(0, 4, 9)", 9},
		{"div(1, 0, -1)", -1},
		{"nz(1)", 1},
		{"1e3", 1000},
	} {
		if got := exprScalar(t, c.src); math.Abs(got-c.want) > 1e-9 {
			t.Errorf("%s = %v, want %v", c.src, got, c.want)
		}
	}
}

func TestExprErrors(t *testing.T) {
	r := &Resolver{Interval: 1}
	for _, src := range []string{"1 +", "(1", "nosuchfn(1)", "corr(1)", ")"} {
		if _, err := r.Eval(src); err == nil {
			t.Errorf("Eval(%q) should have failed", src)
		}
	}
	// Division by zero yields NaN rather than an error, so a rule reports
	// nothing instead of dying.
	v, err := r.Eval("1 / 0")
	if err != nil || !math.IsNaN(v.Num) {
		t.Errorf("1/0 = %v (err %v), want NaN", v.Num, err)
	}
}

func TestExprSeriesElementwise(t *testing.T) {
	r := &Resolver{Interval: 1}
	// Series arithmetic is exercised through the evaluator's own value type.
	a := series(pts(1, 2, 3))
	b := series(pts(10, 20, 30))
	sum, err := binop("+", a, b)
	if err != nil || !sum.IsSeries || len(sum.Points) != 3 || sum.Points[2].V != 33 {
		t.Fatalf("series + series = %+v (err %v)", sum, err)
	}
	scaled, _ := binop("*", a, scalar(2))
	if scaled.Points[1].V != 4 {
		t.Fatalf("series * scalar = %+v", scaled.Points)
	}
	// A reducer over a series collapses it to a scalar.
	got, err := r.call("max", []Val{a})
	if err != nil || got.IsSeries || got.Num != 3 {
		t.Fatalf("max(series) = %+v (err %v)", got, err)
	}
}

func TestExprMissingPropagates(t *testing.T) {
	r := &Resolver{Interval: 1}
	missing := Val{Missing: true, Note: "gone"}
	v, _ := binop("+", scalar(1), missing)
	if !v.Missing {
		t.Error("arithmetic with a missing operand must stay missing")
	}
	if got, _ := r.call("nz", []Val{missing}); got.Missing || got.Num != 0 {
		t.Errorf("nz(missing) = %+v, want 0", got)
	}
	if got, _ := r.call("coalesce", []Val{missing, scalar(7)}); got.Missing || got.Num != 7 {
		t.Errorf("coalesce(missing, 7) = %+v, want 7", got)
	}
	if got, _ := r.call("defined", []Val{missing}); got.Num != 0 {
		t.Errorf("defined(missing) = %+v, want 0", got)
	}
}
