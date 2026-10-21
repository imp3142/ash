package parse

import (
	"math"
	"testing"
)

func TestNumber(t *testing.T) {
	cases := []struct {
		in   string
		want float64
		err  bool
	}{
		// plain
		{"0", 0, false},
		{"1234", 1234, false},
		{"-17", -17, false},
		{"+3.5", 3.5, false},
		// pl_PL decimal comma, as every sysstat tool in notek/ prints it
		{"1,91", 1.91, false},
		{"0,00", 0, false},
		{"100,00", 100, false},
		{"93,65", 93.65, false},
		// grouped thousands
		{"1,234", 1234, false},
		{"1 234 567", 1234567, false},
		// decorations
		{"91%", 91, false},
		{"(12)", 12, false},
		// sizes
		{"65338732 kB", 65338732 * 1024, false},
		{"1,8T", 1.8 * (1 << 40), false},
		{"32 GB", 32 * (1 << 30), false},
		{"976,00m", 976 * (1 << 20), false},
		{"<27,94g", 27.94 * (1 << 30), false},
		{"100,0M", 100 * (1 << 20), false},
		// clock durations -> seconds
		{"0:01.77", 1.77, false},
		{"00:00:15", 15, false},
		// rejected
		{"unlimited", 0, true},
		{"NULL", 0, true},
		{"-", 0, true},
		{"UNREADABLE", 0, true},
		{"not-in-consistent-snapshot", 0, true},
		{"", 0, true},
		{"Średnia:", 0, true},
	}
	for _, c := range cases {
		got, err := Number(c.in)
		if c.err {
			if err == nil {
				t.Errorf("Number(%q) = %v, want error", c.in, got)
			}
			continue
		}
		if err != nil {
			t.Errorf("Number(%q) unexpected error: %v", c.in, err)
			continue
		}
		if math.Abs(got-c.want) > 1e-6*math.Max(1, math.Abs(c.want)) {
			t.Errorf("Number(%q) = %v, want %v", c.in, got, c.want)
		}
	}
}

func TestBool(t *testing.T) {
	for _, c := range []struct {
		in   string
		want bool
	}{
		{"ON", true}, {"OFF", false}, {"YES", true}, {"NO", false},
		{"1", true}, {"0", false}, {"enabled", true}, {"disabled", false},
		{"", false}, {"60", true},
	} {
		if got := Bool(c.in, nil); got != c.want {
			t.Errorf("Bool(%q) = %v, want %v", c.in, got, c.want)
		}
	}
	if !Bool("Primary", []string{"Primary"}) {
		t.Error("Bool with explicit true set failed")
	}
	if Bool("ON", []string{"Primary"}) {
		t.Error("explicit true set should not fall back to the defaults")
	}
}

func TestFieldAt(t *testing.T) {
	f := Fields("  /dev/mapper/root   28658596  25836776  2805436  91% /")
	if v, _ := FieldAt(f, -1); v != "/" {
		t.Errorf("last field = %q, want /", v)
	}
	if v, _ := FieldAt(f, -2); v != "91%" {
		t.Errorf("second-to-last = %q, want 91%%", v)
	}
	if v, _ := FieldAt(f, 0); v != "/dev/mapper/root" {
		t.Errorf("first field = %q", v)
	}
	if _, ok := FieldAt(f, 99); ok {
		t.Error("out-of-range index should not be ok")
	}
}

func TestStripClock(t *testing.T) {
	// 24-hour locale
	_, f, ok := StripClock("10:16:21     all    4,11    0,00    2,16    0,07")
	if !ok || f[0] != "all" || f[4] != "0,07" {
		t.Fatalf("24h: ok=%v fields=%v", ok, f)
	}
	// 12-hour locale: the AM/PM token must not shift field indexes
	_, f, ok = StripClock("10:16:21 AM     all    4,11    0,00    2,16    0,07")
	if !ok || f[0] != "all" || f[4] != "0,07" {
		t.Fatalf("12h: ok=%v fields=%v", ok, f)
	}
	// header and localised average rows carry no clock
	if _, _, ok := StripClock("Średnia:    CPU    %usr   %nice"); ok {
		t.Error("localised average row should be rejected")
	}
	if _, _, ok := StripClock("10:16:20     CPU    %usr"); !ok {
		t.Error("header row with a clock is accepted; row_match must filter it")
	}
}

func TestSplitKVNetstat(t *testing.T) {
	kv, ok := SplitKV("    1203079 total packets received", "netstat", nil, nil, false)
	if !ok || kv.Key != "total packets received" || kv.Value != "1203079" {
		t.Errorf("count-first form: %+v ok=%v", kv, ok)
	}
	kv, ok = SplitKV("    TCPTimeouts: 85", "netstat", nil, nil, false)
	if !ok || kv.Key != "TCPTimeouts" || kv.Value != "85" {
		t.Errorf("label-first form: %+v ok=%v", kv, ok)
	}
	if _, ok := SplitKV("Tcp:", "netstat", nil, nil, false); ok {
		t.Error("section header should not parse as a pair")
	}
}
