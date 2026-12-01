package sessionpressure

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

var fsyncTestNow = time.Date(2026, 12, 1, 3, 0, 0, 0, time.UTC)

// fsyncTestProbe is a probe with a fixed clock and no file. record and once
// run against it directly.
func fsyncTestProbe(stall time.Duration) *FsyncProbe {
	probe := NewFsyncProbe("", stall)
	probe.now = func() time.Time { return fsyncTestNow }
	return probe
}

func recordAt(probe *FsyncProbe, ago, took time.Duration) {
	probe.mu.Lock()
	probe.record(fsyncSample{At: fsyncTestNow.Add(-ago), Duration: took})
	probe.mu.Unlock()
}

func TestFsyncWindowSummarizesTheLastMinute(t *testing.T) {
	probe := fsyncTestProbe(500 * time.Millisecond)
	if window := probe.Window(fsyncTestNow); window.Available || window.Samples != 0 {
		t.Fatalf("empty probe window = %+v", window)
	}
	recordAt(probe, 90*time.Second, 9*time.Second) // outside the window: trimmed by the newer samples
	for i := 0; i < 98; i++ {
		recordAt(probe, 58*time.Second-time.Duration(i)*500*time.Millisecond, 4*time.Millisecond)
	}
	recordAt(probe, 5*time.Second, 700*time.Millisecond)
	recordAt(probe, 2*time.Second, 2500*time.Millisecond)
	window := probe.Window(fsyncTestNow)
	if !window.Available || window.Samples != 100 || window.SlowSamples != 2 {
		t.Fatalf("window = %+v, want 100 samples with 2 slow", window)
	}
	if window.P50MS != 4 || window.P99MS != 700 || window.MaxMS != 2500 {
		t.Fatalf("percentiles = p50 %.1f p99 %.1f max %.1f, want 4 / 700 / 2500", window.P50MS, window.P99MS, window.MaxMS)
	}
	if window.Span != 58*time.Second {
		t.Fatalf("span = %s, want 58s", window.Span)
	}
	if len(probe.recent) != 100 {
		t.Fatalf("recent keeps %d samples, want the 100 inside the window", len(probe.recent))
	}
}

func TestFsyncWindowCountsAStallInFlight(t *testing.T) {
	probe := fsyncTestProbe(500 * time.Millisecond)
	recordAt(probe, 10*time.Second, 3*time.Millisecond)
	probe.inflight = fsyncTestNow.Add(-200 * time.Millisecond)
	if window := probe.Window(fsyncTestNow); window.Samples != 1 || window.MaxMS != 3 || window.InflightMS != 200 {
		t.Fatalf("routine sync in flight changed the window: %+v", window)
	}
	probe.inflight = fsyncTestNow.Add(-3 * time.Second)
	window := probe.Window(fsyncTestNow)
	if window.Samples != 2 || window.SlowSamples != 1 || window.MaxMS != 3000 || window.InflightMS != 3000 {
		t.Fatalf("stalled sync in flight = %+v, want it counted as one slow sample of 3000 ms", window)
	}
	// A stalled sync alone still makes a window: the stall must show while it lasts.
	alone := fsyncTestProbe(500 * time.Millisecond)
	alone.inflight = fsyncTestNow.Add(-2 * time.Second)
	if window := alone.Window(fsyncTestNow); !window.Available || window.Samples != 1 || window.Span != 2*time.Second {
		t.Fatalf("lone stalled sync = %+v", window)
	}
}

func TestFsyncProbeOnceRecordsAndWakes(t *testing.T) {
	probe := fsyncTestProbe(500 * time.Millisecond)
	clock := fsyncTestNow
	probe.now = func() time.Time { return clock }
	probe.sync = func(*os.File) error { clock = clock.Add(5 * time.Millisecond); return nil }
	file, err := os.CreateTemp(t.TempDir(), "probe")
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	buf := make([]byte, fsyncProbeBytes)
	if err := probe.once(file, buf); err != nil {
		t.Fatal(err)
	}
	select {
	case <-probe.Wake():
		t.Fatal("a 5 ms sync must not wake the resident")
	default:
	}
	probe.sync = func(*os.File) error { clock = clock.Add(800 * time.Millisecond); return nil }
	if err := probe.once(file, buf); err != nil {
		t.Fatal(err)
	}
	select {
	case <-probe.Wake():
	default:
		t.Fatal("an 800 ms sync must wake the resident")
	}
	probe.sync = func(*os.File) error { return errors.New("sync failed") }
	if err := probe.once(file, buf); err == nil {
		t.Fatal("a failed sync must return its error")
	}
	if len(probe.recent) != 2 || !probe.inflight.IsZero() {
		t.Fatalf("recent = %d inflight = %v, want 2 recorded syncs and nothing in flight", len(probe.recent), probe.inflight)
	}
	if info, err := file.Stat(); err != nil || info.Size() != fsyncProbeBytes {
		t.Fatalf("probe file size = %v (%v), want %d", info, err, fsyncProbeBytes)
	}
}

func TestFsyncProbeDrainHourResets(t *testing.T) {
	probe := fsyncTestProbe(500 * time.Millisecond)
	if _, ok := probe.DrainHour(); ok {
		t.Fatal("an empty hour must not report")
	}
	recordAt(probe, 50*time.Minute, 3*time.Millisecond)
	recordAt(probe, 20*time.Minute, 900*time.Millisecond)
	probe.fail()
	hour, ok := probe.DrainHour()
	if !ok || hour.Samples != 2 || hour.Failures != 1 || hour.SlowSamples != 1 || hour.MaxMS != 900 || hour.P50MS != 3 {
		t.Fatalf("hour = %+v", hour)
	}
	if !hour.From.Equal(fsyncTestNow.Add(-50 * time.Minute)) {
		t.Fatalf("hour from = %s", hour.From)
	}
	if _, ok := probe.DrainHour(); ok {
		t.Fatal("a drained hour must start empty")
	}
	probe.fail()
	if hour, ok := probe.DrainHour(); !ok || hour.Samples != 0 || hour.Failures != 1 {
		t.Fatalf("an hour with only failures must still report them: %+v", hour)
	}
	for i := 0; i < fsyncProbeHourCap+10; i++ {
		recordAt(probe, time.Second, time.Millisecond)
	}
	if hour, _ := probe.DrainHour(); hour.Samples != fsyncProbeHourCap {
		t.Fatalf("hour buffer holds %d samples, want the cap %d", hour.Samples, fsyncProbeHourCap)
	}
}

func TestFsyncProbeRunSyncsARealFile(t *testing.T) {
	dir := t.TempDir()
	probe := NewFsyncProbe(dir, 500*time.Millisecond)
	probe.Interval = 5 * time.Millisecond
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- probe.Run(ctx) }()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if probe.Window(time.Now()).Samples >= 3 {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if window := probe.Window(time.Now()); !window.Available || window.Samples < 3 {
		t.Fatalf("window after run = %+v", window)
	}
	if info, err := os.Stat(filepath.Join(dir, FsyncProbeFileName)); err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("probe file = %v (%v), want a private file", info, err)
	}
	var nilProbe *FsyncProbe
	if nilProbe.Wake() != nil || nilProbe.Run(context.Background()) != nil || nilProbe.Window(time.Now()).Available {
		t.Fatal("a nil probe must be off")
	}
}

func TestFsyncProbeRunCountsAnUnopenableFile(t *testing.T) {
	probe := NewFsyncProbe(filepath.Join(t.TempDir(), "missing"), 500*time.Millisecond)
	probe.Interval = 5 * time.Millisecond
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Millisecond)
	defer cancel()
	if err := probe.Run(ctx); err != nil {
		t.Fatal(err)
	}
	hour, ok := probe.DrainHour()
	if !ok || hour.Failures == 0 || hour.Samples != 0 {
		t.Fatalf("hour = %+v, want failures and no samples", hour)
	}
	if probe.Window(time.Now()).Available {
		t.Fatal("a probe that cannot sync must report no window")
	}
}
