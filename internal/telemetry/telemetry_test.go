package telemetry

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func TestWriterHealthAndPrivacy(t *testing.T) {
	t.Setenv("SESSION_PRESSURE_TELEMETRY_DIR", t.TempDir())
	t.Setenv("NDEV_PRESSURE_WRAPPER", "")
	t.Setenv("NDEV_TELEMETRY", "1")
	if got := ReadProductWriterHealthSince(time.Now().Add(-time.Hour)); got.Known {
		t.Fatal("missing authority reported known")
	}
	if err := RecordCommand("work.status", time.Now(), 11); err != nil {
		t.Fatal(err)
	}
	h := ReadProductWriterHealthSince(time.Now().Add(-time.Hour))
	if !h.Known || h.Attempted != 1 || h.Written != 1 || h.Failed != 0 || h.Gaps != 0 || h.LatencySamples != 1 {
		t.Fatalf("health %+v", h)
	}
	dir := filepath.Dir(DefaultSourceTelemetryPathAt(ProductSourceID, time.Now()))
	if paths, _ := filepath.Glob(filepath.Join(dir, "events-*.jsonl")); len(paths) != 0 {
		t.Fatalf("expected zero jsonl writes, got %v", paths)
	}
	rows, err := ReadProductEventsRaw(dir)
	if err != nil || len(rows) != 1 {
		t.Fatalf("rows=%d err=%v", len(rows), err)
	}
	raw := rows[0]
	var e Event
	if err = json.Unmarshal(raw, &e); err != nil {
		t.Fatal(err)
	}
	if e.Attrs["outcome"] != "policy_denied" || e.Attrs["operation_id"] != "session.pressure" || e.Attrs["outcome_class"] != "policy_block" || e.Attrs["reason_code"] != "policy_denied" {
		t.Fatalf("event %+v", e)
	}
	if v := ValidateEventPrivacy(e); len(v) != 0 {
		t.Fatal(v)
	}
	e.Attrs["nested"] = map[string]any{"content": []any{"/Users/person/private", "bearer abc"}}
	if v := ValidateEventPrivacy(e); len(v) != 2 {
		t.Fatalf("privacy validation %+v", v)
	}
}

func TestCommandResultClassification(t *testing.T) {
	for _, tc := range []struct {
		exit          int
		gate          bool
		class, reason string
	}{
		{0, false, "success", "none"},
		{0, true, "success", "none"},
		{1, false, "command_failure", "nonzero_exit"},
		{1, true, "expected_negative", "gate_not_satisfied"},
		{2, true, "user_input", "invalid_input"},
		{3, false, "command_failure", "nonzero_exit"},
		{11, false, "policy_block", "policy_denied"},
		{15, false, "policy_block", "policy_denied"},
		{16, false, "command_failure", "nonzero_exit"},
		{124, false, "timeout", "deadline_exceeded"},
		{126, false, "dependency_unavailable", "dependency_launch"},
		{127, false, "dependency_unavailable", "dependency_launch"},
		{129, false, "cancelled", "interrupted"},
		{130, false, "cancelled", "interrupted"},
		{143, false, "cancelled", "interrupted"},
	} {
		t.Run(fmt.Sprintf("exit_%d_gate_%t", tc.exit, tc.gate), func(t *testing.T) {
			t.Setenv("SESSION_PRESSURE_TELEMETRY_DIR", t.TempDir())
			t.Setenv("NDEV_PRESSURE_WRAPPER", "")
			t.Setenv("NDEV_TELEMETRY", "1")
			if err := RecordCommandResult("audit", time.Now(), tc.exit, tc.gate); err != nil {
				t.Fatal(err)
			}
			dir := filepath.Dir(DefaultSourceTelemetryPathAt(ProductSourceID, time.Now()))
			if paths, _ := filepath.Glob(filepath.Join(dir, "events-*.jsonl")); len(paths) != 0 {
				t.Fatalf("expected zero jsonl writes, got %v", paths)
			}
			rows, err := ReadProductEventsRaw(dir)
			if err != nil || len(rows) != 1 {
				t.Fatalf("rows=%d err=%v", len(rows), err)
			}
			raw := rows[0]
			var e Event
			if err := json.Unmarshal(raw, &e); err != nil {
				t.Fatal(err)
			}
			if e.Attrs["outcome_class"] != tc.class || e.Attrs["reason_code"] != tc.reason || e.OK == nil || *e.OK != (tc.exit == 0) {
				t.Fatalf("wrong result: %+v", e)
			}
			if v := ValidateEventPrivacy(e); len(v) != 0 {
				t.Fatal(v)
			}
		})
	}
}
func TestWrapperRecordsExactlyOnce(t *testing.T) {
	t.Setenv("SESSION_PRESSURE_TELEMETRY_DIR", t.TempDir())
	t.Setenv("NDEV_PRESSURE_WRAPPER", "1")
	if err := RecordCommand("doctor", time.Now(), 0); err != nil {
		t.Fatal(err)
	}
	if got := ReadProductWriterHealthSince(time.Now().Add(-time.Hour)); got.Known {
		t.Fatal("factory-wrapped call was recorded by product")
	}
}
func TestCorruptWriterAuthorityIsUnknown(t *testing.T) {
	t.Setenv("SESSION_PRESSURE_TELEMETRY_DIR", t.TempDir())
	p := filepath.Join(filepath.Dir(DefaultSourceTelemetryPathAt(ProductSourceID, time.Now())), ".writer-health-s01.json")
	os.MkdirAll(filepath.Dir(p), 0700)
	os.WriteFile(p, []byte("broken"), 0600)
	if got := ReadProductWriterHealthSince(time.Now().Add(-time.Hour)); got.Known {
		t.Fatal("corrupt writer reported known")
	}
}

func TestConcurrentWriterCountsAndPrivateStream(t *testing.T) {
	t.Setenv("SESSION_PRESSURE_TELEMETRY_DIR", t.TempDir())
	t.Setenv("NDEV_PRESSURE_WRAPPER", "")
	t.Setenv("NDEV_TELEMETRY", "1")
	var wg sync.WaitGroup
	for i := 0; i < 12; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := RecordCommand("status", time.Now(), 0); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	h := ReadProductWriterHealthSince(time.Now().Add(-time.Hour))
	if !h.Known || h.Attempted != 12 || h.Written != 12 || h.Gaps != 0 {
		t.Fatalf("%+v", h)
	}
}
func TestWriterRefusesSymlinkAndCountsFailure(t *testing.T) {
	root := t.TempDir()
	t.Setenv("SESSION_PRESSURE_TELEMETRY_DIR", root)
	t.Setenv("NDEV_PRESSURE_WRAPPER", "")
	t.Setenv("NDEV_TELEMETRY", "1")
	target := filepath.Join(root, "private")
	os.WriteFile(target, []byte("preserve"), 0600)
	path := filepath.Join(filepath.Dir(DefaultSourceTelemetryPathAt(ProductSourceID, time.Now())), ProductEventSpoolFilename)
	os.MkdirAll(filepath.Dir(path), 0700)
	if err := os.Symlink(target, path); err != nil {
		t.Fatal(err)
	}
	if err := RecordCommand("status", time.Now(), 0); err == nil {
		t.Fatal("symlink accepted")
	}
	raw, _ := os.ReadFile(target)
	if string(raw) != "preserve" {
		t.Fatal("target modified")
	}
	h := ReadProductWriterHealthSince(time.Now().Add(-time.Hour))
	if !h.Known || h.Failed != 1 || h.Attempted != 1 {
		t.Fatalf("%+v", h)
	}
}
func TestRetentionArchivesOnlyOwnedExpiredStreams(t *testing.T) {
	dir := t.TempDir()
	old := "events-2020-01-01-s01.jsonl"
	foreign := "events-2020-01-01-sXX.jsonl"
	for _, n := range []string{old, foreign, "events-2026-11-08-s01.jsonl"} {
		os.WriteFile(filepath.Join(dir, n), nil, 0600)
	}
	if err := pruneCommandStreams(dir, time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, old)); !os.IsNotExist(err) {
		t.Fatal("old stream not moved out of the live set")
	}
	// History rule: the aged stream is archived, never deleted.
	if _, err := os.Stat(filepath.Join(dir, old+".gz")); err != nil {
		t.Fatalf("old stream not archived: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, foreign)); err != nil {
		t.Fatal("foreign stream removed")
	}
}

func TestFactoryCommandModesAreNotPaths(t *testing.T) {
	for _, value := range []string{"/perfect-world-review", "/pw-quick"} {
		if got := ValidateEventPrivacy(Event{Attrs: map[string]any{"pw_mode": value}}); len(got) != 0 {
			t.Fatal(got)
		}
	}
	for _, value := range []string{"/Users/person/private", "/perfect-world-review/private"} {
		if got := ValidateEventPrivacy(Event{Attrs: map[string]any{"pw_mode": value}}); len(got) == 0 {
			t.Fatal("accepted path")
		}
	}
	if got := ValidateEventPrivacy(Event{Attrs: map[string]any{"other": "/perfect-world-review"}}); len(got) == 0 {
		t.Fatal("exception escaped exact field")
	}
}

func TestAuthorityTimeoutIsVisibleInsteadOfZeroLoss(t *testing.T) {
	t.Setenv("SESSION_PRESSURE_TELEMETRY_DIR", t.TempDir())
	t.Setenv("NDEV_PRESSURE_WRAPPER", "")
	t.Setenv("NDEV_TELEMETRY", "1")
	dir := filepath.Dir(DefaultSourceTelemetryPathAt(ProductSourceID, time.Now()))
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	shard := (uint64(os.Getpid()) + writerSequence.Load()) % 64
	logPath := filepath.Join(dir, fmt.Sprintf(".writer-health-s%02d.log", shard))
	holder, err := os.OpenFile(logPath, os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		t.Fatal(err)
	}
	defer holder.Close()
	if err := unix.Flock(int(holder.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		t.Fatal(err)
	}
	if err := RecordCommand("status", time.Now(), 0); err == nil {
		t.Fatal("held authority should fail")
	}
	_ = holder.Close()
	h := ReadProductWriterHealthSince(time.Now().Add(-time.Hour))
	if h.Known || h.UnknownReason != "authority_unavailable" || h.FailureClasses["authority_unavailable"] != 1 {
		t.Fatalf("%+v", h)
	}
}

func TestPrunesAgedLatencySlicesWhilePreservingCounts(t *testing.T) {
	t.Setenv("SESSION_PRESSURE_TELEMETRY_DIR", t.TempDir())
	t.Setenv("NDEV_PRESSURE_WRAPPER", "")
	t.Setenv("NDEV_TELEMETRY", "1")
	now := time.Now().UTC()
	dir := filepath.Dir(DefaultSourceTelemetryPathAt(ProductSourceID, now))
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	shard := (uint64(os.Getpid()) + writerSequence.Load()) % 64
	health := filepath.Join(dir, fmt.Sprintf(".writer-health-s%02d.json", shard))
	agedHour := now.Truncate(time.Hour).Add(-72 * time.Hour)
	recentHour := now.Truncate(time.Hour).Add(-2 * time.Hour)
	seed := writerState{
		SchemaVersion: 1,
		StartedAt:     agedHour,
		Buckets: []bucket{
			{Hour: agedHour, Attempted: 5, Written: 5, LatencyUS: []int64{100, 200, 300}},
			{Hour: recentHour, Attempted: 2, Written: 2, LatencyUS: []int64{400, 500}},
		},
	}
	if err := writeState(health, seed); err != nil {
		t.Fatal(err)
	}
	if err := RecordCommand("status", now, 0); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(health)
	if err != nil {
		t.Fatal(err)
	}
	var got writerState
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatal(err)
	}
	var sawAged, sawRecent bool
	for _, b := range got.Buckets {
		if b.Hour.Equal(agedHour) {
			sawAged = true
			if b.Attempted != 5 || b.Written != 5 || len(b.LatencyUS) != 0 {
				t.Fatalf("aged bucket counts/latencies = %+v", b)
			}
		}
		if b.Hour.Equal(recentHour) {
			sawRecent = true
			if len(b.LatencyUS) != 2 {
				t.Fatalf("recent bucket latencies dropped: %+v", b)
			}
		}
	}
	if !sawAged || !sawRecent {
		t.Fatalf("missing expected buckets: aged=%t recent=%t", sawAged, sawRecent)
	}
}

func TestCrashGapAccountingInJournalAndAfterCompaction(t *testing.T) {
	t.Setenv("SESSION_PRESSURE_TELEMETRY_DIR", t.TempDir())
	t.Setenv("NDEV_PRESSURE_WRAPPER", "")
	t.Setenv("NDEV_TELEMETRY", "1")
	now := time.Now().UTC()
	dir := filepath.Dir(DefaultSourceTelemetryPathAt(ProductSourceID, now))
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	health := filepath.Join(dir, ".writer-health-s01.json")
	logPath := filepath.Join(dir, ".writer-health-s01.log")
	// Simulate a process killed after registering Attempted and before writing
	// the terminal result record.
	if err := os.WriteFile(logPath, []byte(fmt.Sprintf("a %d\n", now.Unix())), 0600); err != nil {
		t.Fatal(err)
	}
	h := ReadProductWriterHealthSince(now.Add(-time.Hour))
	if !h.Known || h.Attempted != 1 || h.Written != 0 || h.Failed != 0 || h.Gaps != 1 {
		t.Fatalf("pre-compaction crash gap = %+v", h)
	}
	if err := compactShard(dir, health, logPath, now); err != nil {
		t.Fatal(err)
	}
	h = ReadProductWriterHealthSince(now.Add(-time.Hour))
	if !h.Known || h.Attempted != 1 || h.Written != 0 || h.Failed != 0 || h.Gaps != 1 {
		t.Fatalf("post-compaction crash gap = %+v", h)
	}
}

func TestCompactionCrashIdempotencyAvoidsDoubleCount(t *testing.T) {
	t.Setenv("SESSION_PRESSURE_TELEMETRY_DIR", t.TempDir())
	t.Setenv("NDEV_PRESSURE_WRAPPER", "")
	t.Setenv("NDEV_TELEMETRY", "1")
	now := time.Now().UTC()
	dir := filepath.Dir(DefaultSourceTelemetryPathAt(ProductSourceID, now))
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	health := filepath.Join(dir, ".writer-health-s02.json")
	logPath := filepath.Join(dir, ".writer-health-s02.log")
	first := fmt.Sprintf("a %d\nw %d 250\n", now.Unix(), now.Unix())
	second := fmt.Sprintf("a %d\nw %d 450\n", now.Unix(), now.Unix())
	if err := os.WriteFile(logPath, []byte(first+second), 0600); err != nil {
		t.Fatal(err)
	}
	f, err := os.Open(logPath)
	if err != nil {
		t.Fatal(err)
	}
	dev, ino, err := fileIdentity(f)
	_ = f.Close()
	if err != nil {
		t.Fatal(err)
	}
	// Snapshot already folded `first`, then crashed before rotating logPath, and
	// a later writer appended `second` to the same inode.
	checkpoint := writerState{
		SchemaVersion: 1,
		StartedAt:     now.Truncate(time.Hour),
		Buckets: []bucket{
			{Hour: now.Truncate(time.Hour), Attempted: 1, Written: 1, LatencyUS: []int64{250}},
		},
		JournalDev:    dev,
		JournalIno:    ino,
		JournalOffset: int64(len(first)),
	}
	if err := writeState(health, checkpoint); err != nil {
		t.Fatal(err)
	}
	h := ReadProductWriterHealthSince(now.Add(-time.Hour))
	if !h.Known || h.Attempted != 2 || h.Written != 2 || h.Failed != 0 || h.Gaps != 0 || h.LatencySamples != 2 {
		t.Fatalf("idempotent checkpoint merge = %+v", h)
	}
}

func TestCorruptJournalIsUnknown(t *testing.T) {
	t.Setenv("SESSION_PRESSURE_TELEMETRY_DIR", t.TempDir())
	now := time.Now().UTC()
	dir := filepath.Dir(DefaultSourceTelemetryPathAt(ProductSourceID, now))
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, ".writer-health-s03.log"), []byte("corrupt line\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if got := ReadProductWriterHealthSince(now.Add(-time.Hour)); got.Known {
		t.Fatalf("corrupt journal reported known: %+v", got)
	}
}

// TestConcurrentWriterLatencyUnderContention checks the 100 ms writer p95
// for one writer and for 16 writers in one process. One writer stays far
// below the ceiling on a loaded gate runner. The 16 writers queue on one
// mutex, so their p95 also counts every stall of the thread that holds it:
// with the other test packages running in parallel, one round can take
// several times longer than the next on the same code. The concurrent
// check passes on the first of up to three fresh rounds that meets the
// ceiling. A writer that sleeps, polls or retries under contention misses
// it in every round.
func TestConcurrentWriterLatencyUnderContention(t *testing.T) {
	t.Setenv("NDEV_PRESSURE_WRAPPER", "")
	t.Setenv("NDEV_TELEMETRY", "1")
	const (
		ceilingUS = 100_000
		workers   = 16
		perWorker = 32
		rounds    = 3
	)
	if single := measureWriterLatency(t, 1, perWorker); single.LatencyP95US >= ceilingUS {
		t.Fatalf("single writer p95=%dus exceeded the %dus ceiling (max=%dus)", single.LatencyP95US, ceilingUS, single.LatencyMaxUS)
	}
	var seen []string
	for round := 1; round <= rounds; round++ {
		h := measureWriterLatency(t, workers, perWorker)
		seen = append(seen, fmt.Sprintf("p95=%dus max=%dus", h.LatencyP95US, h.LatencyMaxUS))
		if h.LatencyP95US < ceilingUS {
			t.Logf("concurrent writer rounds: %s", strings.Join(seen, ", "))
			return
		}
	}
	t.Fatalf("concurrent writer p95 exceeded the %dus ceiling in all %d rounds: %s", ceilingUS, rounds, strings.Join(seen, ", "))
}

// measureWriterLatency writes workers*perWorker command events into a fresh
// telemetry directory from workers goroutines and returns its writer health.
func measureWriterLatency(t *testing.T, workers, perWorker int) CLIWriterHealthReport {
	t.Helper()
	t.Setenv("SESSION_PRESSURE_TELEMETRY_DIR", t.TempDir())
	var wg sync.WaitGroup
	errs := make(chan error, workers*perWorker)
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < perWorker; i++ {
				if err := RecordCommand("board", time.Now(), 0); err != nil {
					errs <- err
				}
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
	h := ReadProductWriterHealthSince(time.Now().Add(-time.Hour))
	total := int64(workers * perWorker)
	if !h.Known || h.Attempted != total || h.Written != total || h.Failed != 0 || h.Gaps != 0 {
		t.Fatalf("unexpected writer health for %d workers: %+v", workers, h)
	}
	return h
}

func TestResidentEventsShareTheWriterAndStayPrivate(t *testing.T) {
	t.Setenv("SESSION_PRESSURE_TELEMETRY_DIR", t.TempDir())
	t.Setenv("NDEV_TELEMETRY", "1")
	t.Setenv("NDEV_PRESSURE_WRAPPER", "1") // a wrapper skips command rows, never resident rows
	at := time.Date(2026, 12, 1, 3, 0, 0, 0, time.UTC)
	if err := RecordResidentEvent(FsyncStallEvent, at, map[string]any{"state": "entered", "fsync_p99_ms": 2400.5, "fsync_slow_samples": 4, "resumed": false}); err != nil {
		t.Fatal(err)
	}
	if err := RecordResidentEvent(FsyncLatencyEvent, at, map[string]any{"samples": 1800, "p99_ms": 9.7, "max_ms": 82.8}); err != nil {
		t.Fatal(err)
	}
	if err := RecordResidentEvent("session.pressure.made_up", at, map[string]any{}); err == nil {
		t.Fatal("unknown resident event accepted")
	}
	if err := RecordResidentEvent(FsyncStallEvent, at, map[string]any{"state": "/Users/person/private"}); err == nil {
		t.Fatal("a path in a resident event passed privacy validation")
	}
	h := ReadProductWriterHealthSince(time.Now().Add(-time.Hour))
	if !h.Known || h.Attempted != 2 || h.Written != 2 || h.Failed != 0 {
		t.Fatalf("health %+v", h)
	}
	dir := filepath.Dir(DefaultSourceTelemetryPathAt(ProductSourceID, time.Now()))
	rows, err := ReadProductEventsRaw(dir)
	if err != nil {
		t.Fatal(err)
	}
	events := map[string]Event{}
	for _, raw := range rows {
		var e Event
		if err := json.Unmarshal(raw, &e); err != nil {
			t.Fatal(err)
		}
		events[e.Event] = e
	}
	stall, latency := events[FsyncStallEvent], events[FsyncLatencyEvent]
	if len(events) != 2 || stall.TS != "2026-12-01T03:00:00Z" || stall.Source != ProductSourceID || stall.Attrs["state"] != "entered" || stall.Attrs["fsync_p99_ms"] != 2400.5 {
		t.Fatalf("events = %+v", events)
	}
	if latency.Attrs["samples"] != float64(1800) || latency.Privacy != "local" || latency.OK == nil || !*latency.OK {
		t.Fatalf("latency event = %+v", latency)
	}
	t.Setenv("NDEV_TELEMETRY", "off")
	if err := RecordResidentEvent(FsyncStallEvent, at, map[string]any{"state": "released"}); err != nil {
		t.Fatal(err)
	}
	if h := ReadProductWriterHealthSince(time.Now().Add(-time.Hour)); h.Attempted != 2 {
		t.Fatalf("disabled telemetry still wrote: %+v", h)
	}
}

func TestWorkRunEventsRecordFromTheProductSurface(t *testing.T) {
	t.Setenv("SESSION_PRESSURE_TELEMETRY_DIR", t.TempDir())
	t.Setenv("NDEV_TELEMETRY", "1")
	t.Setenv("NDEV_PRESSURE_WRAPPER", "1") // a wrapper skips command rows, never work run rows
	at := time.Date(2026, 12, 2, 5, 0, 0, 0, time.UTC)
	lease := map[string]any{"action": "lease", "placement": "isolated", "reason": "mounted", "setup_ms": int64(2), "backing_mb": int64(300)}
	if err := RecordWorkRunEvent(TestTmpdirEvent, at, lease); err != nil {
		t.Fatal(err)
	}
	if err := RecordWorkRunEvent(FsyncStallEvent, at, map[string]any{}); err == nil {
		t.Fatal("a resident event was accepted from the work run")
	}
	if err := RecordWorkRunEvent(TestTmpdirEvent, at, map[string]any{"reason": "/private/tmp/pressure-tests-501/0123456789ab"}); err == nil {
		t.Fatal("a path in a work run event passed privacy validation")
	}
	dir := filepath.Dir(DefaultSourceTelemetryPathAt(ProductSourceID, time.Now()))
	rows, err := ReadProductEventsRaw(dir)
	if err != nil {
		t.Fatal(err)
	}
	var events []Event
	for _, raw := range rows {
		var e Event
		if err := json.Unmarshal(raw, &e); err != nil {
			t.Fatal(err)
		}
		events = append(events, e)
	}
	if len(events) != 1 || events[0].Event != TestTmpdirEvent || events[0].Surface != "session-pressure" || events[0].Attrs["placement"] != "isolated" || events[0].TS != "2026-12-02T05:00:00Z" {
		t.Fatalf("events = %+v", events)
	}
}
