package sessionpressure

import (
	"context"
	"fmt"
	"math"
	"strings"
	"testing"
	"time"
)

func TestSamplerHostCPURollingAverageSmoothsSingleSpikeAndTracksSustainedLoad(t *testing.T) {
	now := time.Date(2026, 7, 13, 12, 0, 0, 0, time.UTC)
	sampler := testSampler(now)
	sampler.now = func() time.Time { return now }

	// Step through cumulative Mach CPU ticks at 15s intervals:
	//   t=0s  -> baseline (busy=0, total=1000)
	//   t=15s -> 20% live (delta busy=200, total=1000) -> rolling over 15s = 20%
	//   t=30s -> 100% live spike (delta busy=1000, total=1000) -> rolling over 30s = 60% (NOT 100%!)
	//   t=45s -> 100% sustained (delta busy=1000, total=1000) -> rolling over [15s..45s] (30s) = 100%
	ticks := []hostCPUTicks{
		{Busy: 0, Total: 1000},
		{Busy: 200, Total: 2000},
		{Busy: 1200, Total: 3000},
		{Busy: 2200, Total: 4000},
	}
	idx := 0
	sampler.hostCPUSource = func() (hostCPUTicks, error) {
		reading := ticks[idx]
		if idx < len(ticks)-1 {
			idx++
		}
		return reading, nil
	}

	// Seed baseline at t=0 without waiting.
	if _, err := sampler.sampleHostCPUReading(context.Background(), false); err == nil {
		t.Fatal("expected initial baseline initialization error")
	}

	policy := DefaultPolicy(16 * 1024)

	// t=15s: 20% live, 20% rolling over 15s.
	now = now.Add(15 * time.Second)
	snap1, err := sampler.Sample(context.Background(), policy)
	if err != nil {
		t.Fatal(err)
	}
	if !snap1.HostCPURollingAvailable || math.Abs(snap1.HostCPULivePercent-20) > 0.1 || math.Abs(snap1.HostCPURollingPercent-20) > 0.1 {
		t.Fatalf("t=15s unexpected live/rolling: live=%.2f rolling=%.2f window=%.0fms", snap1.HostCPULivePercent, snap1.HostCPURollingPercent, snap1.HostCPURollingWindowMS)
	}

	// t=30s: 100% live spike, 60% rolling over 30s.
	now = now.Add(15 * time.Second)
	snap2, err := sampler.Sample(context.Background(), policy)
	if err != nil {
		t.Fatal(err)
	}
	if math.Abs(snap2.HostCPULivePercent-100) > 0.1 {
		t.Fatalf("t=30s live=%.2f, want 100", snap2.HostCPULivePercent)
	}
	if math.Abs(snap2.HostCPURollingPercent-60) > 0.1 || snap2.HostCPURollingWindowMS < 29000 {
		t.Fatalf("t=30s single spike was not smoothed by rolling window: rolling=%.2f window=%.0fms", snap2.HostCPURollingPercent, snap2.HostCPURollingWindowMS)
	}

	// t=45s: second consecutive 100% interval; window trims t=0 and covers [15s..45s] -> 100% rolling.
	now = now.Add(15 * time.Second)
	snap3, err := sampler.Sample(context.Background(), policy)
	if err != nil {
		t.Fatal(err)
	}
	if math.Abs(snap3.HostCPULivePercent-100) > 0.1 || math.Abs(snap3.HostCPURollingPercent-100) > 0.1 {
		t.Fatalf("t=45s sustained load did not reach 100%% rolling: live=%.2f rolling=%.2f window=%.0fms", snap3.HostCPULivePercent, snap3.HostCPURollingPercent, snap3.HostCPURollingWindowMS)
	}
	if snap3.HostCPURollingWindowMS < 29000 || snap3.HostCPURollingWindowMS > 31000 {
		t.Fatalf("t=45s rolling window=%.0fms, want ~30000ms", snap3.HostCPURollingWindowMS)
	}
}

func TestBuildHostConsumersPreservesTopCPUProcessOutsideRSSCap(t *testing.T) {
	processes := make([]Process, 0, maxProjectedHostConsumers+4)
	for i := range maxProjectedHostConsumers + 2 {
		processes = append(processes, Process{
			PID:          100 + i,
			Executable:   fmt.Sprintf("heavy-mem-%02d", i),
			RSSKB:        int64((500 - i) * 1024),
			CPUPercent:   0.5,
			CPUAvailable: true,
		})
	}
	processes = append(processes, Process{
		PID:          9999,
		Executable:   "python3",
		RSSKB:        20 * 1024,
		CPUPercent:   198.4,
		CPUAvailable: true,
	})
	consumers := buildHostConsumers(processes, nil)
	if len(consumers) != maxProjectedHostConsumers {
		t.Fatalf("len=%d, want %d", len(consumers), maxProjectedHostConsumers)
	}
	if consumers[0].Executable != "heavy-mem-00" {
		t.Fatalf("primary RSS consumer changed: got %s", consumers[0].Executable)
	}
	foundCPU := false
	for _, c := range consumers {
		if c.Executable == "python3" && c.CPUPercentSum >= 198 {
			foundCPU = true
			break
		}
	}
	if !foundCPU {
		t.Fatalf("high-CPU low-RSS process was dropped by top-%d RSS cap: %+v", maxProjectedHostConsumers, consumers)
	}
}

func TestSnapshotSummaryIncludesTopCPUConsumer(t *testing.T) {
	snapshot := Snapshot{
		Level:          LevelRed,
		FreePercent:    43,
		HostCPUPercent: 99.8,
		AgentTreeCount: 4,
		AgentRSSSumMB:  6847,
		GuardRole:      "resident",
		TopAgentTrees:  []AgentTree{{Agent: "claude", RootPID: 77918, RSSSumMB: 3499, CPUPercentSum: 0.4, CPUAvailable: true}},
		TopHostConsumers: []HostConsumer{
			{Executable: "claude", ProcessCount: 2, RSSSumMB: 3499, CPUPercentSum: 0.4, CPUAvailable: true},
			{Executable: "python3", ProcessCount: 2, RSSSumMB: 45, CPUPercentSum: 199.2, CPUAvailable: true},
		},
		Reasons: []string{"host CPU 99.8% >= red 95.0%"},
	}
	summary := snapshot.Summary()
	if !strings.Contains(summary, "top=claude:77918 3499MB") {
		t.Fatalf("missing memory top agent: %s", summary)
	}
	if !strings.Contains(summary, "top_cpu=python3(2) 199%") {
		t.Fatalf("missing CPU culprit attribution: %s", summary)
	}

	// Fallback to TopAgentTrees when TopHostConsumers is absent.
	agentOnly := Snapshot{
		Level:         LevelWarning,
		TopAgentTrees: []AgentTree{{Agent: "codex", RootPID: 4242, RSSSumMB: 900, CPUPercentSum: 85.4, CPUAvailable: true}},
	}
	if got := agentOnly.Summary(); !strings.Contains(got, "top_cpu=codex:4242 85%") {
		t.Fatalf("missing agent fallback top_cpu: %s", got)
	}

	// Omitted when no consumer has meaningful CPU.
	idle := Snapshot{Level: LevelNormal}
	if got := idle.Summary(); strings.Contains(got, "top_cpu=") {
		t.Fatalf("unexpected top_cpu on empty snapshot: %s", got)
	}
}
