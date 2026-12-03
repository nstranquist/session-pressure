package sessionpressure

import (
	"context"
	"strings"
	"testing"
	"time"
)

func TestKernelWaitHealthDetectsPersistentStuckProcesses(t *testing.T) {
	sample1 := `
    1 Us   /sbin/launchd
  100 Ss   /usr/sbin/syslogd
  200 U    transient-io
 3337 ?E   (agentguard.test)
 3339 ?E   (agentledger.test)
38973 U    sync
52907 Us   /System/Library/Frameworks/CoreServices.framework/Versions/A/Frameworks/FSEvents.framework/Versions/A/Support/fseventsd
`
	sample2 := `
    1 Us   /sbin/launchd
  100 Ss   /usr/sbin/syslogd
 3337 ?E   (agentguard.test)
 3339 ?E   (agentledger.test)
38973 U    sync
52907 Us   /System/Library/Frameworks/CoreServices.framework/Versions/A/Frameworks/FSEvents.framework/Versions/A/Support/fseventsd
`
	calls := 0
	report := inspectKernelWaitWith(context.Background(), func(context.Context) ([]kernelWaitProc, error) {
		calls++
		if calls == 1 {
			return parseKernelWaitPS(sample1), nil
		}
		return parseKernelWaitPS(sample2), nil
	}, 0)
	if report == nil || !report.Checked || !report.Degraded() {
		t.Fatalf("report = %+v, want degraded", report)
	}
	if !report.FseventsdStuck || !report.SyncStuck {
		t.Fatalf("expected fseventsd and sync stuck, got %+v", report)
	}
	if report.ExitingCount != 2 || report.UninterruptibleCount != 2 {
		t.Fatalf("counts = %+v, want exiting=2 uninterruptible=2 (transient PID 200 filtered)", report)
	}

	warnings, fixes := formatKernelWaitWarnings(*report)
	if len(warnings) < 2 || !strings.Contains(warnings[0], "fseventsd") {
		t.Fatalf("unexpected warnings: %v", warnings)
	}
	if len(fixes) == 0 || !strings.Contains(fixes[0], "reboot") {
		t.Fatalf("unexpected fixes: %v", fixes)
	}
}

func TestKernelWaitHealthSkipsSecondSampleWhenClean(t *testing.T) {
	calls := 0
	report := inspectKernelWaitWith(context.Background(), func(context.Context) ([]kernelWaitProc, error) {
		calls++
		return parseKernelWaitPS("1 Ss /sbin/launchd\n100 Ss /usr/sbin/syslogd\n"), nil
	}, time.Second)
	if calls != 1 {
		t.Fatalf("calls = %d, want 1 when sample 1 is clean", calls)
	}
	if report == nil || !report.Checked || report.Degraded() {
		t.Fatalf("report = %+v, want clean checked report", report)
	}
}

func TestBuildPressureDoctorSurfacesKernelWaitDegradation(t *testing.T) {
	now := time.Now().UTC()
	policy, launchd, latest := healthyDoctorFixtures(now)
	doc := BuildPressureDoctor(PressureDoctorInput{
		Now:       now,
		Dir:       t.TempDir(),
		Policy:    policy,
		Persisted: true,
		Launchd:   launchd,
		Latest:    latest,
		HasLatest: true,
		KernelWait: &KernelWaitReport{
			Checked:              true,
			FseventsdStuck:       true,
			ExitingCount:         5,
			UninterruptibleCount: 1,
		},
	})
	if doc.OK {
		t.Fatal("doctor.OK = true with wedged fseventsd, want false")
	}
	joined := strings.Join(doc.Warnings, "\n")
	if !strings.Contains(joined, "fseventsd") || !strings.Contains(joined, "5 exiting") {
		t.Fatalf("missing kernel wait warnings: %v", doc.Warnings)
	}
}
