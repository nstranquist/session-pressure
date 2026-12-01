package sessionpressure

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func fsyncStallThresholds() Thresholds {
	return Thresholds{FsyncStallMS: defaultFsyncStallMS, FsyncReleaseMS: defaultFsyncReleaseMS}
}

// fsyncSnapshot is a sample at offset from fsyncTestNow carrying one probe
// window of a full minute.
func fsyncSnapshot(offset time.Duration, maxMS float64, slow int) Snapshot {
	snapshot := Snapshot{Timestamp: fsyncTestNow.Add(offset)}
	applyFsyncWindow(&snapshot, FsyncWindow{Available: true, Samples: 30, P50MS: 4, P99MS: maxMS, MaxMS: maxMS, SlowSamples: slow, Span: fsyncProbeWindow})
	return snapshot
}

func TestFsyncStallLatchEntersOnTwoSlowSyncs(t *testing.T) {
	var latch fsyncStallLatch
	thresholds := fsyncStallThresholds()
	one := fsyncSnapshot(0, 2400, 1)
	if _, changed := latch.advance(&one, thresholds); changed || latch.latched || one.FsyncStallLatched {
		t.Fatal("one slow sync is a blip, not a stall")
	}
	two := fsyncSnapshot(15*time.Second, 4100, 2)
	two.CoordinatedWork = CoordinatedWorkSnapshot{Available: true, LeaseCount: 3}
	transition, changed := latch.advance(&two, thresholds)
	if !changed || transition.State != FsyncStallEntered || transition.Resumed || !two.FsyncStallLatched || !two.FsyncStallSince.Equal(two.Timestamp) {
		t.Fatalf("entry = %+v changed=%t snapshot latched=%t", transition, changed, two.FsyncStallLatched)
	}
	if transition.MaxMS != 4100 || transition.SlowSamples != 2 || transition.CoordinatedLeases != 3 || !transition.Since.Equal(two.Timestamp) {
		t.Fatalf("entry fields = %+v", transition)
	}
	// Two samples just under the limit do not latch.
	var under fsyncStallLatch
	near := fsyncSnapshot(0, 499, 2)
	if _, changed := under.advance(&near, thresholds); changed {
		t.Fatal("syncs under the stall limit must not latch")
	}
}

func TestFsyncStallLatchHoldsUntilAWholeCalmWindow(t *testing.T) {
	var latch fsyncStallLatch
	thresholds := fsyncStallThresholds()
	enter := fsyncSnapshot(0, 6700, 3)
	if _, changed := latch.advance(&enter, thresholds); !changed {
		t.Fatal("stall did not latch")
	}
	steps := []struct {
		offset  time.Duration
		maxMS   float64
		span    time.Duration
		latched bool
	}{
		{15 * time.Second, 300, fsyncProbeWindow, true},       // between release and stall: hysteresis holds
		{30 * time.Second, 120, 20 * time.Second, true},       // calm but the window is too short
		{45 * time.Second, 7900, fsyncProbeWindow, true},      // worse again
		{60 * time.Second, 249, fsyncStallReleaseSpan, false}, // a whole calm window releases
	}
	for i, step := range steps {
		snapshot := Snapshot{Timestamp: fsyncTestNow.Add(step.offset)}
		applyFsyncWindow(&snapshot, FsyncWindow{Available: true, Samples: 30, P99MS: step.maxMS, MaxMS: step.maxMS, Span: step.span})
		transition, changed := latch.advance(&snapshot, thresholds)
		if latch.latched != step.latched || snapshot.FsyncStallLatched != step.latched {
			t.Fatalf("step %d: latched=%t snapshot=%t, want %t", i, latch.latched, snapshot.FsyncStallLatched, step.latched)
		}
		if step.latched && (changed || !snapshot.FsyncStallSince.Equal(enter.Timestamp)) {
			t.Fatalf("step %d: a held latch must keep its entry time and stay quiet (%+v)", i, transition)
		}
		if !step.latched {
			if !changed || transition.State != FsyncStallReleased || transition.EpisodeSeconds != 60 || transition.WorstMS != 7900 {
				t.Fatalf("release = %+v changed=%t", transition, changed)
			}
			if !snapshot.FsyncStallSince.IsZero() || latch != (fsyncStallLatch{}) {
				t.Fatalf("release left state behind: since=%s latch=%+v", snapshot.FsyncStallSince, latch)
			}
		}
	}
}

func TestFsyncStallLatchFailsOpenWithoutEvidence(t *testing.T) {
	thresholds := fsyncStallThresholds()
	var latch fsyncStallLatch
	enter := fsyncSnapshot(0, 3000, 2)
	latch.advance(&enter, thresholds)
	blind := Snapshot{Timestamp: fsyncTestNow.Add(15 * time.Second)}
	transition, changed := latch.advance(&blind, thresholds)
	if !changed || transition.State != FsyncStallReleased || blind.FsyncStallLatched || latch.latched {
		t.Fatalf("a probe with no window must release the derate: %+v", transition)
	}
	off := Thresholds{}
	var unset fsyncStallLatch
	stall := fsyncSnapshot(0, 9000, 5)
	if _, changed := unset.advance(&stall, off); changed || stall.FsyncStallLatched {
		t.Fatal("a zero stall limit must turn the latch off")
	}
	var nilLatch *fsyncStallLatch
	if _, changed := nilLatch.advance(&stall, thresholds); changed {
		t.Fatal("a nil latch must do nothing")
	}
}

func TestFsyncStallLatchResumesAcrossARestart(t *testing.T) {
	thresholds := fsyncStallThresholds()
	since := fsyncTestNow.Add(-4 * time.Minute)
	latest := Snapshot{Timestamp: fsyncTestNow.Add(-30 * time.Second), FsyncStallLatched: true, FsyncStallSince: since, FsyncMaxMS: 5200}
	var latch fsyncStallLatch
	latch.resume(latest, fsyncTestNow)
	if !latch.latched || !latch.since.Equal(since) || latch.worstMS != 5200 {
		t.Fatalf("resumed latch = %+v", latch)
	}
	// The first sample after a restart still shows a slow window: one resumed entry, then quiet.
	first := fsyncSnapshot(0, 1800, 1)
	transition, changed := latch.advance(&first, thresholds)
	if !changed || transition.State != FsyncStallEntered || !transition.Resumed || !transition.Since.Equal(since) || !first.FsyncStallLatched {
		t.Fatalf("resumed entry = %+v changed=%t", transition, changed)
	}
	second := fsyncSnapshot(15*time.Second, 1800, 1)
	if _, changed := latch.advance(&second, thresholds); changed {
		t.Fatal("a resumed entry must be emitted once")
	}
	for name, predecessor := range map[string]Snapshot{
		"stale":     {Timestamp: fsyncTestNow.Add(-fsyncStallResumeMaxAge - time.Second), FsyncStallLatched: true},
		"future":    {Timestamp: fsyncTestNow.Add(time.Minute), FsyncStallLatched: true},
		"unlatched": {Timestamp: fsyncTestNow.Add(-10 * time.Second)},
	} {
		var fresh fsyncStallLatch
		fresh.resume(predecessor, fsyncTestNow)
		if fresh.latched {
			t.Errorf("%s predecessor resumed the latch", name)
		}
	}
	var noSince fsyncStallLatch
	noSince.resume(Snapshot{Timestamp: fsyncTestNow.Add(-10 * time.Second), FsyncStallLatched: true}, fsyncTestNow)
	if !noSince.since.Equal(fsyncTestNow.Add(-10 * time.Second)) {
		t.Fatalf("a predecessor without since must resume from its timestamp, got %s", noSince.since)
	}
}

func TestFsyncPolicyDefaultsValidationAndLegacyFill(t *testing.T) {
	policy := DefaultPolicy(48 * 1024)
	if policy.Thresholds.FsyncStallMS != 500 || policy.Thresholds.FsyncReleaseMS != 250 {
		t.Fatalf("default fsync thresholds = %g / %g", policy.Thresholds.FsyncStallMS, policy.Thresholds.FsyncReleaseMS)
	}
	for name, change := range map[string]func(*Thresholds){
		"release at stall": func(t *Thresholds) { t.FsyncReleaseMS = t.FsyncStallMS },
		"release over":     func(t *Thresholds) { t.FsyncReleaseMS = t.FsyncStallMS + 1 },
		"zero release":     func(t *Thresholds) { t.FsyncReleaseMS = 0 },
		"negative stall":   func(t *Thresholds) { t.FsyncStallMS, t.FsyncReleaseMS = -1, -2 },
	} {
		bad := DefaultPolicy(48 * 1024)
		change(&bad.Thresholds)
		if err := bad.Validate(); err == nil || !strings.Contains(err.Error(), "fsync") {
			t.Errorf("%s validated: %v", name, err)
		}
	}
	legacy := DefaultPolicy(16 * 1024)
	legacy.Thresholds.FsyncStallMS, legacy.Thresholds.FsyncReleaseMS = 0, 0
	body, err := json.Marshal(legacy)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "policy.json")
	if err := os.WriteFile(path, body, 0o600); err != nil {
		t.Fatal(err)
	}
	loaded, _, err := LoadPolicy(path, 16*1024)
	if err != nil {
		t.Fatal(err)
	}
	if loaded.Thresholds.FsyncStallMS != 500 || loaded.Thresholds.FsyncReleaseMS != 250 {
		t.Fatalf("legacy policy fsync thresholds = %g / %g", loaded.Thresholds.FsyncStallMS, loaded.Thresholds.FsyncReleaseMS)
	}
}

func TestDoctorExplainsAnFsyncStall(t *testing.T) {
	policy := DefaultPolicy(48 * 1024)
	policy.Enabled = true
	policy.WorkLimits.Admission = WorkAdmissionWeighted
	now := fsyncTestNow
	in := PressureDoctorInput{Now: now, Policy: policy, HasLatest: true, Latest: Snapshot{Timestamp: now}}
	if warnings := fsyncStallDoctorWarnings(in); len(warnings) != 0 {
		t.Fatalf("calm host warned: %q", warnings)
	}
	in.Latest.FsyncProbeAvailable, in.Latest.FsyncStallLatched, in.Latest.FsyncStallSince = true, true, now.Add(-90*time.Second)
	in.Latest.FsyncP99MS, in.Latest.FsyncMaxMS, in.Latest.FsyncSlowSamples, in.Latest.FsyncSamples = 2400, 4100, 4, 26
	got := strings.Join(fsyncStallDoctorWarnings(in), "\n")
	for _, want := range []string{"fsync stall for 1m30s", "p99 2400 ms", "max 4100 ms", "4 of 26 probe syncs over 500 ms", "report-only"} {
		if !strings.Contains(got, want) {
			t.Fatalf("warning %q lacks %q", got, want)
		}
	}
	in.Policy.WorkLimits.Admission = WorkAdmissionResource
	if got := strings.Join(fsyncStallDoctorWarnings(in), "\n"); !strings.Contains(got, "new work waits or goes remote while other leases run; a lone start runs (resource admission)") {
		t.Fatalf("resource admission warning = %q", got)
	}
}

func TestMonitorObservesFsyncStallsAndHours(t *testing.T) {
	store := NewTelemetryStore(t.TempDir())
	monitor := NewMonitor(nil, store, DefaultPolicy(48*1024))
	clock := fsyncTestNow.Add(10 * time.Minute)
	monitor.Now = func() time.Time { return clock }
	probe := fsyncTestProbe(500 * time.Millisecond)
	monitor.FsyncProbe = probe
	var transitions []FsyncStallTransition
	var hours []FsyncHour
	monitor.FsyncStallNotifier = func(transition FsyncStallTransition) error { transitions = append(transitions, transition); return nil }
	monitor.FsyncHourNotifier = func(hour FsyncHour) error { hours = append(hours, hour); return nil }
	var latch fsyncStallLatch
	var stats monitorStats
	hour := fsyncTestNow.Truncate(time.Hour)

	record := func(at time.Time, took time.Duration) {
		probe.mu.Lock()
		probe.record(fsyncSample{At: at, Duration: took})
		probe.mu.Unlock()
	}
	record(clock.Add(-30*time.Second), 2600*time.Millisecond)
	record(clock.Add(-10*time.Second), 4100*time.Millisecond)
	snapshot := Snapshot{Timestamp: clock}
	if err := monitor.observeFsync(&snapshot, &latch, &hour, &stats); err != nil {
		t.Fatal(err)
	}
	if !snapshot.FsyncProbeAvailable || snapshot.FsyncSamples != 2 || snapshot.FsyncMaxMS != 4100 || !snapshot.FsyncStallLatched {
		t.Fatalf("snapshot fsync fields = %+v", snapshot)
	}
	if len(transitions) != 1 || transitions[0].State != FsyncStallEntered || stats.transitionEventMaxBytes == 0 {
		t.Fatalf("transitions = %+v stats=%+v", transitions, stats)
	}
	if len(hours) != 0 {
		t.Fatal("the hour has not changed yet")
	}

	// A calm minute later in the next hour: release, and the past hour drains.
	clock = fsyncTestNow.Add(time.Hour + time.Minute)
	for i := 0; i < 30; i++ {
		record(clock.Add(-58*time.Second+time.Duration(i)*2*time.Second), 3*time.Millisecond)
	}
	snapshot = Snapshot{Timestamp: clock}
	if err := monitor.observeFsync(&snapshot, &latch, &hour, &stats); err != nil {
		t.Fatal(err)
	}
	if snapshot.FsyncStallLatched || len(transitions) != 2 || transitions[1].State != FsyncStallReleased || transitions[1].WorstMS != 4100 {
		t.Fatalf("release transitions = %+v snapshot latched=%t", transitions, snapshot.FsyncStallLatched)
	}
	if len(hours) != 1 || hours[0].Samples != 32 || hours[0].SlowSamples != 2 || !hour.Equal(clock.Truncate(time.Hour)) {
		t.Fatalf("hours = %+v current hour %s", hours, hour)
	}
	events, err := store.ReadEvents(100, time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	var states []string
	for _, event := range events {
		if event.Event == FsyncStallTransitionEvent && event.FsyncStall != nil {
			states = append(states, event.FsyncStall.State)
		}
	}
	if strings.Join(states, ",") != "entered,released" {
		t.Fatalf("resident events = %v", states)
	}
	// No probe: the snapshot keeps no fsync fields and nothing is recorded.
	monitor.FsyncProbe = nil
	bare := Snapshot{Timestamp: clock}
	if err := monitor.observeFsync(&bare, &latch, &hour, &stats); err != nil || bare.FsyncProbeAvailable || len(transitions) != 2 {
		t.Fatalf("probe-less monitor changed state: %+v err=%v", bare, err)
	}
}

func TestFsyncWakeEndsTheResidentSleep(t *testing.T) {
	wake := make(chan struct{}, 1)
	wake <- struct{}{}
	started := time.Now()
	if !waitForResidentSample(context.Background(), t.TempDir(), DefaultPolicy(48*1024), 10*time.Minute, wake) {
		t.Fatal("a wake must end the sleep with a sample")
	}
	if waited := time.Since(started); waited > 2*time.Second {
		t.Fatalf("woke after %s", waited)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if waitForResidentSample(ctx, t.TempDir(), DefaultPolicy(48*1024), 10*time.Minute, nil) {
		t.Fatal("a cancelled resident must stop, and a nil wake must never fire")
	}
}

func TestResidentSamplesOftenWhileAStallIsLatched(t *testing.T) {
	policy := DefaultPolicy(16 * 1024)
	calm := residentSampleDelay(policy, LevelNormal, false)
	if calm <= fsyncStallLatchedSampleInterval {
		t.Fatalf("calm delay %v is not above the latched cap; the test proves nothing", calm)
	}
	if got := residentSampleDelay(policy, LevelNormal, true); got != fsyncStallLatchedSampleInterval {
		t.Fatalf("latched delay = %v, want %v", got, fsyncStallLatchedSampleInterval)
	}
}

func TestAdmissionHostProbeCarriesOnlyAFreshFsyncVerdict(t *testing.T) {
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	policy := DefaultPolicy(16 * 1024)
	limit := time.Duration(policy.SampleIntervalSeconds*2+15) * time.Second
	latched := func(age time.Duration) *Snapshot {
		return &Snapshot{
			Timestamp: now.Add(-age), FsyncProbeAvailable: true, FsyncStallLatched: true, FsyncStallSince: now.Add(-age - time.Minute),
			FsyncSamples: 30, FsyncP99MS: 2400, FsyncMaxMS: 4100, FsyncSlowSamples: 6, FsyncWindowSeconds: 60,
		}
	}
	fresh, err := testSampler(now).SampleHost(context.Background(), policy, latched(fsyncStallLatchedSampleInterval))
	if err != nil {
		t.Fatal(err)
	}
	if !fresh.FsyncProbeAvailable || !fresh.FsyncStallLatched || fresh.FsyncP99MS != 2400 || fresh.FsyncMaxMS != 4100 || fresh.FsyncSlowSamples != 6 {
		t.Fatalf("fresh latched verdict not carried: %+v", fresh)
	}
	stale, err := testSampler(now).SampleHost(context.Background(), policy, latched(limit+time.Second))
	if err != nil {
		t.Fatal(err)
	}
	if stale.FsyncProbeAvailable || stale.FsyncStallLatched || stale.FsyncP99MS != 0 {
		t.Fatalf("stale verdict must fail open: %+v", stale)
	}
}

func TestWorkStatsCountFsyncStallHoldsAsIODeferrals(t *testing.T) {
	base := time.Date(2026, 12, 1, 14, 0, 0, 0, time.UTC)
	event := func(kind WorkEventType, offset time.Duration, dimension string) WorkEvent {
		value := WorkEvent{SchemaVersion: WorkEventSchemaVersion, OperationID: "op-" + dimension, Event: kind, Class: WorkClassTest, Weight: 4, Timestamp: base.Add(offset), PressureDimension: dimension}
		if kind != WorkEventQueued {
			value.LeaseID = "lease-" + dimension
		}
		return value
	}
	events := []WorkEvent{
		event(WorkEventQueued, 0, "io"), event(WorkEventAcquired, 90*time.Second, "io"), event(WorkEventCompleted, 2*time.Minute, "io"),
		event(WorkEventQueued, 0, "memory"), event(WorkEventCompleted, time.Minute, "memory"),
	}
	stats := SummarizeWorkEvents(events, base.Add(-time.Hour), base.Add(time.Hour))
	if stats.ReviewSignals.IODeferrals != 1 || stats.ReviewSignals.MemoryDeferrals != 1 {
		t.Fatalf("io=%d memory=%d; an fsync stall hold must not count as memory", stats.ReviewSignals.IODeferrals, stats.ReviewSignals.MemoryDeferrals)
	}
}
