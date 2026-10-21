package parse

import "testing"

func TestTSBlocks(t *testing.T) {
	lines := []string{
		"TS 1789028181.003719328 2026-09-10 10:16:21",
		"MemTotal:       65338732 kB",
		"TS 1789028182.005276364 2026-09-10 10:16:22",
		"MemTotal:       65338732 kB",
	}
	b := TSBlocks(lines)
	if len(b) != 2 {
		t.Fatalf("got %d blocks, want 2", len(b))
	}
	if b[0].Time.Unix() != 1789028181 || b[1].Index != 1 {
		t.Errorf("block metadata wrong: %+v", b)
	}
	// A file with no markers is a single block.
	if got := TSBlocks([]string{"a", "b"}); len(got) != 1 || len(got[0].Lines) != 2 {
		t.Errorf("unmarked file: %+v", got)
	}
}

func TestBoxBlocks(t *testing.T) {
	lines := []string{
		"+-----+-----+",
		"| Variable_name | Value |",
		"+-----+-----+",
		"| Threads_running | 2 |",
		"| Multi | -----BEGIN KEY-----",
		"AAAA",
		"-----END KEY-----",
		" |",
		"+-----+-----+",
		"| Variable_name | Value |",
		"+-----+-----+",
		"| Threads_running | 7 |",
		"+-----+-----+",
	}
	blocks := BoxBlocks(lines)
	if len(blocks) != 2 {
		t.Fatalf("got %d blocks, want 2", len(blocks))
	}
	if blocks[0][0].Key != "Threads_running" || blocks[0][0].Value != "2" {
		t.Errorf("first pair: %+v", blocks[0][0])
	}
	if len(blocks[0]) != 2 || blocks[0][1].Key != "Multi" {
		t.Fatalf("multi-line value not rejoined: %+v", blocks[0])
	}
	if blocks[1][0].Value != "7" {
		t.Errorf("second block: %+v", blocks[1][0])
	}
}

func TestRecordsBlocksAndSamples(t *testing.T) {
	lines := []string{
		"",
		"select a from metadata_locks",
		"",
		"*************************** 1. row ***************************",
		"       processlist_id: 55",
		"          LOCK_STATUS: GRANTED",
		"",
		"select b from table_handles",
		"",
		"",
		"select a from metadata_locks",
		"",
		"*************************** 1. row ***************************",
		"       processlist_id: 56",
		"          LOCK_STATUS: PENDING",
	}
	recs := Records(lines)
	if len(recs) != 2 {
		t.Fatalf("got %d records, want 2", len(recs))
	}
	if recs[0].Block != "select a from metadata_locks" || recs[0].Sample != 0 {
		t.Errorf("first record: block=%q sample=%d", recs[0].Block, recs[0].Sample)
	}
	// The second occurrence of the same statement is the next snapshot.
	if recs[1].Sample != 1 {
		t.Errorf("second record sample = %d, want 1", recs[1].Sample)
	}
	if v, _ := recs[1].Get("LOCK_STATUS"); v != "PENDING" {
		t.Errorf("field lookup failed: %q", v)
	}
	// Case-insensitive lookup, because SHOW and P_S disagree on case.
	if v, _ := recs[0].Get("lock_status"); v != "GRANTED" {
		t.Errorf("case-insensitive lookup failed: %q", v)
	}
}

func TestSections(t *testing.T) {
	lines := []string{
		"# Percona Toolkit System Summary Report ######",
		"    Hostname | notek",
		"# Processor ##################",
		"  Processors | physical = 1, cores = 12, virtual = 14",
	}
	secs := Sections(lines)
	if len(secs) != 2 {
		t.Fatalf("got %d sections, want 2", len(secs))
	}
	if secs[1].Name != "Processor" {
		t.Errorf("section name = %q", secs[1].Name)
	}
	label, val, ok := LabelValue(secs[0].Lines[0])
	if !ok || label != "Hostname" || val != "notek" {
		t.Errorf("LabelValue: %q=%q ok=%v", label, val, ok)
	}
}
