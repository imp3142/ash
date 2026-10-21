// Package parse holds the locale-tolerant scanners shared by every extractor.
//
// pt-stalk runs whatever tools the customer's box has, under the customer's
// locale. The notek/ reference collection was taken on a pl_PL host, so iostat,
// vmstat, mpstat, top and df all print "1,91" for 1.91 and localise every
// column header ("Średnia:", "System plików", "UŻYTK."). Rules therefore index
// columns positionally and numbers are parsed here, never with a bare
// strconv.ParseFloat.
package parse

import (
	"errors"
	"strconv"
	"strings"
	"time"
)

var ErrNotNumber = errors.New("not a number")

// Number parses a numeric token from tool output. It accepts:
//   - "1234", "1.91", "1,91"      (dot or comma decimal separator)
//   - "1 234 567", "1,234,567"    (grouped thousands)
//   - "91%", "+3.4", "(12)"       (decorations)
//   - "1.8T", "624356k", "12 MB"  (IEC/SI size suffixes, scaled to bytes)
//   - "0:01.77", "00:00:15"       (clock durations, scaled to seconds)
//   - "unlimited", "-", "NULL"    (rejected)
func Number(s string) (float64, error) {
	t := strings.TrimSpace(s)
	t = strings.Trim(t, "()[]<>")
	t = strings.TrimSuffix(t, ".")
	if t == "" {
		return 0, ErrNotNumber
	}
	switch strings.ToLower(t) {
	case "-", "null", "unlimited", "n/a", "na", "none", "?", "unknown", "unknown!":
		return 0, ErrNotNumber
	}
	if strings.Count(t, ":") >= 1 && strings.IndexFunc(t, isAlpha) < 0 {
		if v, err := duration(t); err == nil {
			return v, nil
		}
	}
	neg := false
	if strings.HasPrefix(t, "-") {
		neg, t = true, t[1:]
	} else if strings.HasPrefix(t, "+") {
		t = t[1:]
	}
	t = strings.TrimPrefix(t, "<") // lvdisplay prints "<27,94g"

	mult := 1.0
	// A trailing unit/suffix. Longest match first so "kB" wins over "k".
	for _, sfx := range suffixes {
		if len(t) > len(sfx.s) && strings.EqualFold(t[len(t)-len(sfx.s):], sfx.s) {
			mult = sfx.m
			t = strings.TrimSpace(t[:len(t)-len(sfx.s)])
			break
		}
	}
	t = strings.TrimSuffix(t, "%")
	t = strings.TrimSpace(t)

	// Normalise separators: the last of . or , that is followed by 1-3 digits
	// and is the only one of its kind is the decimal point; every other
	// separator groups thousands.
	t = normalizeSeparators(t)
	if t == "" {
		return 0, ErrNotNumber
	}
	v, err := strconv.ParseFloat(t, 64)
	if err != nil {
		return 0, ErrNotNumber
	}
	v *= mult
	if neg {
		v = -v
	}
	return v, nil
}

type suffix struct {
	s string
	m float64
}

// Ordered longest-first within each family.
var suffixes = []suffix{
	{"KiB", 1 << 10}, {"MiB", 1 << 20}, {"GiB", 1 << 30}, {"TiB", 1 << 40}, {"PiB", 1 << 50},
	{" kB", 1 << 10}, {" MB", 1 << 20}, {" GB", 1 << 30}, {" TB", 1 << 40}, {" PB", 1 << 50},
	{"kB", 1 << 10}, {"MB", 1 << 20}, {"GB", 1 << 30}, {"TB", 1 << 40}, {"PB", 1 << 50},
	{"k", 1 << 10}, {"K", 1 << 10}, {"M", 1 << 20}, {"G", 1 << 30}, {"T", 1 << 40}, {"P", 1 << 50},
	{"m", 1 << 20}, {"g", 1 << 30}, {"t", 1 << 40},
}

func normalizeSeparators(t string) string {
	t = strings.ReplaceAll(t, " ", "")
	t = strings.ReplaceAll(t, " ", "")
	t = strings.ReplaceAll(t, "_", "")
	dots, commas := strings.Count(t, "."), strings.Count(t, ",")
	switch {
	case dots == 0 && commas == 0:
		return t
	case dots > 0 && commas > 0:
		// Whichever appears last is the decimal separator.
		if strings.LastIndex(t, ",") > strings.LastIndex(t, ".") {
			return strings.ReplaceAll(strings.ReplaceAll(t, ".", ""), ",", ".")
		}
		return strings.ReplaceAll(t, ",", "")
	case commas == 1:
		if tail := t[strings.Index(t, ",")+1:]; len(tail) == 3 && !strings.Contains(t, ".") && looksGrouped(t) {
			return strings.ReplaceAll(t, ",", "")
		}
		return strings.Replace(t, ",", ".", 1)
	case commas > 1:
		return strings.ReplaceAll(t, ",", "")
	case dots == 1:
		return t
	default: // dots > 1: grouped thousands, e.g. "1.234.567"
		return strings.ReplaceAll(t, ".", "")
	}
}

// looksGrouped reports whether "1,234" should read as 1234 rather than 1.234.
// Ambiguous by construction; grouping is assumed only when the leading run of
// digits is 1-3 long and the whole token is digits and one comma, which is what
// thousands grouping always looks like.
func looksGrouped(t string) bool {
	i := strings.Index(t, ",")
	return i >= 1 && i <= 3 && allDigits(t[:i]) && allDigits(t[i+1:])
}

func allDigits(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

func isAlpha(r rune) bool {
	return (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z')
}

// duration parses [[HH:]MM:]SS[.frac] into seconds (top's CZAS+/TIME+ column,
// ps's TIME column, pt-summary uptime).
func duration(t string) (float64, error) {
	parts := strings.Split(t, ":")
	if len(parts) > 3 {
		return 0, ErrNotNumber
	}
	total := 0.0
	for _, p := range parts {
		p = strings.TrimSpace(strings.Replace(p, ",", ".", 1))
		v, err := strconv.ParseFloat(p, 64)
		if err != nil {
			return 0, ErrNotNumber
		}
		total = total*60 + v
	}
	return total, nil
}

// DateTime parses the timestamp formats MySQL puts in a column: a plain
// DATETIME, one with fractional seconds, or an ISO-8601 instant. It exists so
// that the age of a row -- how long a transaction has been open -- can be
// computed against the snapshot that captured it.
func DateTime(s string) (time.Time, bool) {
	return DateTimeIn(s, time.Local)
}

// DateTimeIn is DateTime read in loc. A layout that carries its own offset
// keeps it.
func DateTimeIn(s string, loc *time.Location) (time.Time, bool) {
	t := strings.TrimSpace(s)
	switch t {
	case "", "NULL", "0000-00-00 00:00:00":
		return time.Time{}, false
	}
	for _, layout := range []string{
		"2006-01-02 15:04:05.999999",
		"2006-01-02 15:04:05",
		"2006-01-02T15:04:05.999999Z07:00",
		"2006-01-02T15:04:05Z07:00",
		"2006-01-02T15:04:05",
	} {
		// Parsed in the local zone: pt-stalk's TS markers and MySQL's
		// DATETIME columns are both wall-clock on the same host, so the two
		// are comparable only if they are read the same way.
		if v, err := time.ParseInLocation(layout, t, loc); err == nil {
			return v, true
		}
	}
	return time.Time{}, false
}

// Bool interprets a token as a boolean using MySQL/kernel conventions.
func Bool(s string, trueSet []string) bool {
	t := strings.TrimSpace(s)
	for _, c := range trueSet {
		if strings.EqualFold(c, t) {
			return true
		}
	}
	if len(trueSet) > 0 {
		return false
	}
	switch strings.ToLower(t) {
	case "on", "yes", "y", "true", "1", "enabled", "enable", "always":
		return true
	}
	if v, err := Number(t); err == nil {
		return v != 0
	}
	return false
}

// Fields splits a line into whitespace-separated fields.
func Fields(line string) []string { return strings.Fields(line) }

// FieldAt returns fields[i], where a negative i counts back from the end
// (-1 is the last field). Positional indexing keeps the rules working when the
// tool's column headers are localised.
func FieldAt(fields []string, i int) (string, bool) {
	if i < 0 {
		i = len(fields) + i
	}
	if i < 0 || i >= len(fields) {
		return "", false
	}
	return fields[i], true
}
