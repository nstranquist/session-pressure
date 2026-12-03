package sessionpressure

import (
	"context"
	"fmt"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"
)

// KernelWaitReport summarizes processes persistently stuck in kernel
// uninterruptible wait (U) or exiting (?E/E) states. A wedged volume mount on
// macOS leaves fseventsd or sync in U and test binaries in ?E until reboot.
type KernelWaitReport struct {
	Checked              bool `json:"checked"`
	FseventsdStuck       bool `json:"fseventsd_stuck"`
	SyncStuck            bool `json:"sync_stuck"`
	ExitingCount         int  `json:"exiting_count"`
	UninterruptibleCount int  `json:"uninterruptible_count"`
}

// Degraded reports whether the host shows persistent kernel-wait symptoms that
// can hang builds or FSEvents consumers until a reboot.
func (r KernelWaitReport) Degraded() bool {
	return r.Checked && (r.FseventsdStuck || r.SyncStuck || r.ExitingCount > 0 || r.UninterruptibleCount >= 5)
}

type kernelWaitProc struct {
	pid     int
	exiting bool
	unint   bool
	base    string
}

// InspectKernelWait runs a read-only two-sample ps check on macOS. When the
// first sample finds zero U/E candidates it returns immediately with no delay;
// otherwise it confirms persistence after 150 ms so transient disk I/O never
// triggers a warning.
func InspectKernelWait(ctx context.Context) *KernelWaitReport {
	if runtime.GOOS != "darwin" {
		return nil
	}
	return inspectKernelWaitWith(ctx, sampleKernelWaitPS, 150*time.Millisecond)
}

func inspectKernelWaitWith(ctx context.Context, sample func(context.Context) ([]kernelWaitProc, error), confirmDelay time.Duration) *KernelWaitReport {
	if ctx == nil {
		ctx = context.Background()
	}
	first, err := sample(ctx)
	if err != nil {
		return nil
	}
	if len(first) == 0 {
		return &KernelWaitReport{Checked: true}
	}
	if confirmDelay > 0 {
		timer := time.NewTimer(confirmDelay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil
		case <-timer.C:
		}
	}
	second, err := sample(ctx)
	if err != nil {
		return nil
	}
	report := intersectKernelWaitSamples(first, second)
	return &report
}

func sampleKernelWaitPS(ctx context.Context) ([]kernelWaitProc, error) {
	probeCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	out, err := exec.CommandContext(probeCtx, "/bin/ps", "-A", "-o", "pid=,state=,comm=").Output()
	if err != nil {
		return nil, err
	}
	return parseKernelWaitPS(string(out)), nil
}

// parseKernelWaitPS extracts processes in macOS uninterruptible wait (U) or
// exiting (E, such as ?E) states from `ps -A -o pid=,state=,comm=` output.
func parseKernelWaitPS(output string) []kernelWaitProc {
	var procs []kernelWaitProc
	for _, raw := range strings.Split(output, "\n") {
		line := strings.TrimSpace(raw)
		if line == "" {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 3 {
			continue
		}
		pid, err := strconv.Atoi(fields[0])
		if err != nil || pid <= 1 {
			continue
		}
		state := fields[1]
		exiting := strings.Contains(state, "E")
		unint := strings.Contains(state, "U")
		if !exiting && !unint {
			continue
		}
		comm := strings.Join(fields[2:], " ")
		base := strings.Trim(filepath.Base(comm), "()")
		procs = append(procs, kernelWaitProc{
			pid:     pid,
			exiting: exiting,
			unint:   unint,
			base:    base,
		})
	}
	return procs
}

// intersectKernelWaitSamples keeps only PIDs that remained stuck across both
// samples, filtering out transient <1 ms disk I/O waits.
func intersectKernelWaitSamples(first, second []kernelWaitProc) KernelWaitReport {
	report := KernelWaitReport{Checked: true}
	firstByPID := make(map[int]kernelWaitProc, len(first))
	for _, p := range first {
		firstByPID[p.pid] = p
	}
	for _, p := range second {
		prev, ok := firstByPID[p.pid]
		if !ok {
			continue
		}
		if prev.exiting && p.exiting {
			report.ExitingCount++
		}
		if prev.unint && p.unint {
			report.UninterruptibleCount++
			switch p.base {
			case "fseventsd":
				report.FseventsdStuck = true
			case "sync":
				report.SyncStuck = true
			}
		}
	}
	return report
}

func formatKernelWaitWarnings(r KernelWaitReport) (warnings, fixes []string) {
	if !r.Degraded() {
		return nil, nil
	}
	if r.FseventsdStuck {
		warnings = append(warnings, "kernel wait: fseventsd is stuck in uninterruptible wait (U); FSEvents and Swift/Xcode builds can hang until reboot")
	}
	var parts []string
	if r.ExitingCount > 0 {
		parts = append(parts, fmt.Sprintf("%d exiting (?E)", r.ExitingCount))
	}
	if r.UninterruptibleCount > 0 {
		parts = append(parts, fmt.Sprintf("%d uninterruptible (U)", r.UninterruptibleCount))
	}
	if r.SyncStuck {
		parts = append(parts, "global sync stuck")
	}
	if len(parts) > 0 && (!r.FseventsdStuck || r.ExitingCount > 0 || r.SyncStuck || r.UninterruptibleCount > 1) {
		warnings = append(warnings, "kernel wait: "+strings.Join(parts, ", "))
	}
	fixes = append(fixes, "reboot this host to clear stuck kernel wait processes and wedged mounts")
	return warnings, fixes
}
