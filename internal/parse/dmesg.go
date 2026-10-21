package parse

import (
	"regexp"
	"strconv"
	"strings"
	"time"
)

// The kernel log reaches a ticket in four shapes, depending on how it was
// taken:
//
//	[ 1234.567890] msg                        dmesg: seconds since boot
//	[Mo Apr 20 10:58:28 2026] msg             dmesg -T: the host's clock,
//	                                          weekday and month in its locale
//	2026-04-20T10:58:28,123456+02:00 msg      dmesg --time-format iso
//	Apr 20 10:58:28 host kernel: msg          syslog / journalctl -k, no year
//
// DmesgStamp reads whichever a line carries.

// DmesgStampKind says which of those a line used.
type DmesgStampKind int

const (
	DmesgNone DmesgStampKind = iota
	// DmesgUptime is seconds since boot: a time only once the boot is
	// known.
	DmesgUptime
	// DmesgClock is the host's wall clock with no zone (-T, syslog).
	DmesgClock
	// DmesgZoned is an ISO stamp with its offset.
	DmesgZoned
)

// DmesgStamp is a kernel-log line's time. For DmesgUptime, Uptime is the
// seconds since boot and Time is zero.
type DmesgStamp struct {
	Kind   DmesgStampKind
	Time   time.Time
	Uptime float64
	// Rest is the message after the stamp (after "kernel:" for syslog).
	Rest string
}

var (
	dmesgUptimeRe = regexp.MustCompile(`^\[\s*(\d+\.\d+)\]\s?(.*)$`)
	dmesgHumanRe  = regexp.MustCompile(`^\[\s*\S+\s+(\S+)\s+(\d{1,2})\s+(\d{1,2}):(\d\d):(\d\d)\s+(\d{4})\]\s?(.*)$`)
	// dmesg --time-format iso always prints microseconds after a comma,
	// which is what tells it from the many other tools that stamp ISO times.
	dmesgISORe    = regexp.MustCompile(`^(\d{4})-(\d\d)-(\d\d)T(\d\d):(\d\d):(\d\d),\d{6}([+-]\d\d:?\d\d|Z)\s(.*)$`)
	dmesgSyslogRe = regexp.MustCompile(`^(\S+)\s+(\d{1,2})\s+(\d{1,2}):(\d\d):(\d\d)\s+\S+\s+kernel:\s?(.*)$`)
)

// monthNames maps the first three letters of a month's name, lowercased, in
// the locales dmesg -T and syslog are usually read in, to the month. Where
// two languages share an abbreviation they mean the same month.
var monthNames = func() map[string]time.Month {
	m := map[string]time.Month{}
	for i, names := range [][]string{
		{"jan", "sty", "gen", "ene", "janv"},
		{"feb", "fév", "fev", "lut"},
		{"mar", "mär", "mrz", "mrt"},
		{"apr", "avr", "abr", "kwi"},
		{"may", "mai", "mag", "maj", "mei"},
		{"jun", "jui", "giu", "cze"},
		{"jul", "lug", "lip"},
		{"aug", "aoû", "ago", "sie"},
		{"sep", "set", "wrz"},
		{"oct", "okt", "ott", "out", "paź", "paz"},
		{"nov", "lis"},
		{"dec", "dez", "déc", "dic", "gru"},
	} {
		for _, n := range names {
			m[n] = time.Month(i + 1)
		}
	}
	// French "juin"/"juil" share "jui": tell them apart by the fourth letter.
	return m
}()

func monthOf(s string) (time.Month, bool) {
	r := []rune(strings.ToLower(strings.TrimSuffix(s, ".")))
	if n, err := strconv.Atoi(string(r)); err == nil && n >= 1 && n <= 12 {
		return time.Month(n), true
	}
	if len(r) < 3 {
		return 0, false
	}
	if len(r) >= 4 && string(r[:3]) == "jui" {
		if r[3] == 'l' {
			return time.July, true
		}
		return time.June, true
	}
	m, ok := monthNames[string(r[:3])]
	return m, ok
}

// ParseDmesgLine reads a kernel-log line's stamp. year is used for syslog
// lines, which carry none; 0 leaves them undated.
func ParseDmesgLine(line string, year int) (DmesgStamp, bool) {
	if m := dmesgUptimeRe.FindStringSubmatch(line); m != nil {
		f, _ := strconv.ParseFloat(m[1], 64)
		return DmesgStamp{Kind: DmesgUptime, Uptime: f, Rest: m[2]}, true
	}
	if m := dmesgHumanRe.FindStringSubmatch(line); m != nil {
		mon, ok := monthOf(m[1])
		if !ok {
			return DmesgStamp{}, false
		}
		t := clock(atoi(m[6]), mon, m[2], m[3], m[4], m[5])
		return DmesgStamp{Kind: DmesgClock, Time: t, Rest: m[7]}, true
	}
	if m := dmesgISORe.FindStringSubmatch(line); m != nil {
		zone := strings.Replace(m[7], ":", "", 1)
		s := strings.Join([]string{m[1], "-", m[2], "-", m[3], "T", m[4], ":", m[5], ":", m[6]}, "")
		var t time.Time
		var err error
		if zone == "Z" {
			t, err = time.Parse("2006-01-02T15:04:05", s)
		} else {
			t, err = time.Parse("2006-01-02T15:04:05-0700", s+zone)
		}
		if err != nil {
			return DmesgStamp{}, false
		}
		return DmesgStamp{Kind: DmesgZoned, Time: t.UTC(), Rest: m[8]}, true
	}
	if m := dmesgSyslogRe.FindStringSubmatch(line); m != nil {
		mon, ok := monthOf(m[1])
		if !ok {
			return DmesgStamp{}, false
		}
		var t time.Time
		if year > 0 {
			t = clock(year, mon, m[2], m[3], m[4], m[5])
		}
		return DmesgStamp{Kind: DmesgClock, Time: t, Rest: m[6]}, true
	}
	return DmesgStamp{}, false
}

func atoi(s string) int { n, _ := strconv.Atoi(s); return n }

func clock(y int, mon time.Month, d, h, mi, s string) time.Time {
	return time.Date(y, mon, atoi(d), atoi(h), atoi(mi), atoi(s), 0, time.UTC)
}

// LooksLikeDmesg reports whether lines are a kernel log: most stamped lines
// carry a kernel-log stamp, and there are enough of them to be sure.
func LooksLikeDmesg(lines []string) bool {
	stamped, total := 0, 0
	for _, ln := range lines {
		if strings.TrimSpace(ln) == "" || strings.HasPrefix(ln, " ") || strings.HasPrefix(ln, "\t") {
			continue
		}
		total++
		if _, ok := ParseDmesgLine(ln, 2000); ok {
			stamped++
		}
	}
	return stamped >= 5 && stamped*10 >= total*7
}
