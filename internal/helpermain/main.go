// Package helpermain implements the resident SessionPressure helper shared by
// cmd/session-pressure-helper and sessionpressure/daemon so release and factory
// builds cannot drift.
package helpermain

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"syscall"
	"time"

	"github.com/nstranquist/session-pressure/internal/notifyinbox"
	"github.com/nstranquist/session-pressure/internal/telemetry"
	"github.com/nstranquist/session-pressure/sessionpressure"
)

type cleanupBridgePolicy struct {
	Enabled                 bool                  `json:"enabled"`
	Enforce                 bool                  `json:"enforce"`
	AutoGraduateProcessOnly bool                  `json:"auto_graduate_process_only"`
	AutoGraduateNative      bool                  `json:"auto_graduate_native_providers"`
	BrowserEnabled          bool                  `json:"browser_enabled"`
	DevSessionEnabled       bool                  `json:"dev_session_enabled"`
	DockerWorkspaceEnabled  bool                  `json:"docker_workspace_enabled"`
	ObservationStartedAt    time.Time             `json:"observation_started_at"`
	TriggerLevel            sessionpressure.Level `json:"trigger_level"`
	SustainSamples          int                   `json:"sustain_samples"`
}

type commandResourceCleaner struct {
	dir            string
	controlBinary  string
	controlDigest  string
	pressurePolicy sessionpressure.Policy
	timeout        time.Duration
	runControl     func(context.Context, string, []byte) ([]byte, error)
}

const cleanupBridgeTimeout = 30 * time.Second
const cleanupBridgeObservationWindow = 7 * 24 * time.Hour

func (policy cleanupBridgePolicy) autoGraduationDue(now time.Time) bool {
	if policy.ObservationStartedAt.IsZero() {
		return false
	}
	if !policy.Enforce {
		return policy.AutoGraduateProcessOnly && !now.Before(policy.ObservationStartedAt.Add(cleanupBridgeObservationWindow))
	}
	if !policy.AutoGraduateNative {
		return false
	}
	switch {
	case !policy.BrowserEnabled:
		return !now.Before(policy.ObservationStartedAt.Add(2 * cleanupBridgeObservationWindow))
	case !policy.DevSessionEnabled:
		return !now.Before(policy.ObservationStartedAt.Add(3 * cleanupBridgeObservationWindow))
	case !policy.DockerWorkspaceEnabled:
		return !now.Before(policy.ObservationStartedAt.Add(4 * cleanupBridgeObservationWindow))
	default:
		return false
	}
}

func (cleaner commandResourceCleaner) MaybeRelieve(ctx context.Context, snapshot sessionpressure.Snapshot) (sessionpressure.ResourceCleanupResult, error) {
	var result sessionpressure.ResourceCleanupResult
	body, err := os.ReadFile(filepath.Join(cleaner.dir, "cleanup-policy.json"))
	if os.IsNotExist(err) {
		return result, nil
	}
	if err != nil {
		return result, err
	}
	var policy cleanupBridgePolicy
	if err := json.Unmarshal(body, &policy); err != nil {
		return result, fmt.Errorf("decode cleanup bridge policy: %w", err)
	}
	if !policy.Enabled {
		return result, nil
	}
	if policy.Enforce && policy.AutoGraduateProcessOnly {
		return result, fmt.Errorf("cleanup bridge policy cannot enforce while auto-graduation remains scheduled")
	}
	graduationDue := policy.autoGraduationDue(time.Now().UTC())
	if !policy.Enforce && !graduationDue {
		return result, nil
	}
	if graduationDue && (snapshot.GuardRole != "resident" || !snapshot.GuardBudgetOK || !snapshot.GuardBaselineProven || !snapshot.ProcessInventoryFresh) {
		return result, nil
	}
	if policy.TriggerLevel != sessionpressure.LevelRed && policy.TriggerLevel != sessionpressure.LevelCritical {
		return result, fmt.Errorf("cleanup bridge trigger level %q is invalid", policy.TriggerLevel)
	}
	if policy.Enforce && !graduationDue {
		if policy.SustainSamples < 2 || snapshot.MemoryConsecutiveSamples < policy.SustainSamples {
			return result, nil
		}
		memoryLevel := sessionpressure.EvaluateMemoryPressure(snapshot, cleaner.pressurePolicy).Level
		if !memoryLevel.AtLeast(policy.TriggerLevel) {
			return result, nil
		}
	}
	if cleaner.controlBinary == "" {
		return result, fmt.Errorf("%s is not configured", sessionpressure.ControlBinaryEnv)
	}
	if err := sessionpressure.VerifyControlBinary(cleaner.controlBinary, cleaner.controlDigest); err != nil {
		return result, fmt.Errorf("verify cleanup control binary: %w", err)
	}
	payload, err := json.Marshal(snapshot)
	if err != nil {
		return result, err
	}
	timeout := cleaner.timeout
	if timeout <= 0 {
		timeout = cleanupBridgeTimeout
	}
	commandCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	runControl := cleaner.runControl
	controlMaxRSSMB := float64(0)
	if runControl == nil {
		runControl = func(runCtx context.Context, binary string, input []byte) ([]byte, error) {
			command := exec.CommandContext(runCtx, binary, "--json", "session", "pressure", "cleanup", "enforce")
			command.Stdin = bytes.NewReader(input)
			output, commandErr := command.CombinedOutput()
			controlMaxRSSMB = processStateMaxRSSMB(command.ProcessState)
			return output, commandErr
		}
	}
	controlStarted := time.Now()
	output, err := runControl(commandCtx, cleaner.controlBinary, payload)
	result.ControlExecuted = true
	result.ControlDurationMS = float64(time.Since(controlStarted).Microseconds()) / 1000
	result.ControlMaxRSSMB = controlMaxRSSMB
	if err != nil {
		if errors.Is(commandCtx.Err(), context.DeadlineExceeded) {
			return result, fmt.Errorf("cleanup bridge exceeded %s deadline: %w", timeout, context.DeadlineExceeded)
		}
		return result, fmt.Errorf("cleanup bridge: %w: %s", err, bytes.TrimSpace(output))
	}
	var response struct {
		Result sessionpressure.ResourceCleanupResult `json:"result"`
	}
	if err := json.Unmarshal(output, &response); err != nil {
		return result, fmt.Errorf("decode cleanup bridge result: %w", err)
	}
	response.Result.ControlExecuted = result.ControlExecuted
	response.Result.ControlDurationMS = result.ControlDurationMS
	response.Result.ControlMaxRSSMB = result.ControlMaxRSSMB
	return response.Result, nil
}

func processStateMaxRSSMB(state *os.ProcessState) float64 {
	if state == nil {
		return 0
	}
	usage, ok := state.SysUsage().(*syscall.Rusage)
	if !ok || usage.Maxrss <= 0 {
		return 0
	}
	maxRSS := float64(usage.Maxrss)
	if runtime.GOOS != "darwin" {
		maxRSS *= 1024
	}
	return maxRSS / (1024 * 1024)
}

// Main runs the resident helper or one of its gated work modes.
func Main() {
	if len(os.Args) > 1 {
		switch os.Args[1] {
		case "work-run":
			os.Exit(runWorkCommand(os.Args[2:]))
		case "work-batch":
			os.Exit(runWorkBatchCommand(os.Args[2:]))
		case sessionpressure.WorkChildMode:
			if err := sessionpressure.RunGatedWorkChild(os.Args[2:]); err != nil {
				fmt.Fprintln(os.Stderr, "session-pressure: gated child:", err)
				os.Exit(125)
			}
			return
		case sessionpressure.WorkBatchChildMode:
			os.Exit(sessionpressure.RunWorkBatchChild(os.Args[2:], os.Stdout, os.Stderr))
		}
		fatal(fmt.Errorf("unknown helper mode %q", os.Args[1]))
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx); err != nil {
		fatal(err)
	}
}

func runWorkBatchCommand(args []string) int {
	options, err := sessionpressure.ParseWorkBatchArgs(args)
	if err != nil {
		fmt.Fprintln(os.Stderr, "session-pressure:", err)
		return 2
	}
	manifest, err := sessionpressure.ReadWorkBatchManifest(options.File, os.Stdin)
	if err != nil {
		fmt.Fprintln(os.Stderr, "session-pressure:", err)
		return 2
	}
	dir, err := sessionpressure.DataDir()
	if err != nil {
		fmt.Fprintln(os.Stderr, "session-pressure:", err)
		return 1
	}
	policy, persisted, err := sessionpressure.LoadPolicy(sessionpressure.PolicyPath(dir), 0)
	if err != nil {
		fmt.Fprintln(os.Stderr, "session-pressure:", err)
		return 1
	}
	if !persisted {
		fmt.Fprintln(os.Stderr, "session-pressure: policy is not initialized; run session-pressure policy init")
		return 1
	}
	options.RetentionDays = policy.RetentionDays
	code, err := sessionpressure.RunWorkBatch(
		newWorkRunCoordinator(dir, policy.WorkLimits),
		options,
		manifest,
		func() sessionpressure.Admission {
			return sessionpressure.ConfiguredWorkAdmission(context.Background(), manifest.Class)
		},
		sessionpressure.WorkRunStreams{Stdin: os.Stdin, Stdout: os.Stdout, Stderr: os.Stderr},
	)
	if err != nil {
		fmt.Fprintln(os.Stderr, "session-pressure:", err)
	}
	return code
}

// runWorkCommand runs one work run and records which side set its exit
// status in the wrapper's exit report (sessionpressure.WorkExitReportEnv).
func runWorkCommand(args []string) int {
	reportPath := sessionpressure.TakeWorkExitReportPath()
	code, source := runWorkCommandSource(args, reportPath)
	if err := sessionpressure.WriteWorkExitReport(reportPath, sessionpressure.WorkExitReport{Source: source, ExitCode: &code}); err != nil {
		fmt.Fprintln(os.Stderr, "session-pressure:", err)
	}
	return code
}

func runWorkCommandSource(args []string, reportPath string) (int, sessionpressure.WorkExitSource) {
	own := sessionpressure.WorkExitSourceSessionPressure
	options, err := sessionpressure.ParseWorkRunArgs(args)
	if err != nil {
		fmt.Fprintln(os.Stderr, "session-pressure:", err)
		return 2, own
	}
	dir, err := sessionpressure.DataDir()
	if err != nil {
		fmt.Fprintln(os.Stderr, "session-pressure:", err)
		return 1, own
	}
	policy, persisted, err := sessionpressure.LoadPolicy(sessionpressure.PolicyPath(dir), 0)
	if err != nil {
		fmt.Fprintln(os.Stderr, "session-pressure:", err)
		return 1, own
	}
	if !persisted {
		fmt.Fprintln(os.Stderr, "session-pressure: policy is not initialized; run session-pressure policy init")
		return 1, own
	}
	options.RetentionDays = policy.RetentionDays
	options.ExitReportPath = reportPath
	code, err := sessionpressure.RunWorkCommandWithExpressReuse(
		newWorkRunCoordinator(dir, policy.WorkLimits),
		options,
		func() sessionpressure.Admission {
			return sessionpressure.ConfiguredWorkAdmission(context.Background(), options.Class)
		},
		sessionpressure.WorkAdmissionRetryInterval,
		sessionpressure.WorkRunStreams{Stdin: os.Stdin, Stdout: os.Stdout, Stderr: os.Stderr},
	)
	if err != nil {
		fmt.Fprintln(os.Stderr, "session-pressure:", err)
	}
	return code, sessionpressure.WorkExitSourceFor(err)
}

// newWorkRunCoordinator is the coordinator for leased work: test leases get
// TMPDIR on the test volume, and each placement reaches product telemetry.
func newWorkRunCoordinator(dir string, limits sessionpressure.WorkLimits) *sessionpressure.WorkCoordinator {
	return sessionpressure.NewWorkCoordinator(dir, limits).WithTestVolume(sessionpressure.TestVolumeForLimits(limits), recordTestTmpdir)
}

// recordTestTmpdir exports one test TMPDIR placement or volume reclaim. A
// failed export never changes the run.
func recordTestTmpdir(report sessionpressure.TestTmpdirReport) {
	_ = telemetry.RecordWorkRunEvent(telemetry.TestTmpdirEvent, time.Now(), testTmpdirAttrs(report))
}

// testTmpdirAttrs holds numbers, booleans and closed-vocabulary labels only.
func testTmpdirAttrs(report sessionpressure.TestTmpdirReport) map[string]any {
	attrs := map[string]any{"action": report.Action, "reason": report.Reason}
	switch report.Action {
	case sessionpressure.TestTmpdirActionLease:
		attrs["placement"] = string(report.Placement)
		attrs["setup_ms"] = report.SetupMilliseconds
		if report.Placement == sessionpressure.TestTmpdirIsolated {
			attrs["generation"] = report.Generation
			attrs["used_mb"] = report.UsedMB
		}
	case sessionpressure.TestTmpdirActionReclaim:
		attrs["resident_mb"] = report.ResidentMB
		attrs["used_mb"] = report.UsedMB
		attrs["swept_dirs"] = report.SweptDirs
		attrs["detached"] = report.Detached
		attrs["generation"] = report.Generation
		attrs["retired_detached"] = report.RetiredDetached
	case sessionpressure.TestTmpdirActionRotate:
		attrs["resident_mb"] = report.ResidentMB
		attrs["used_mb"] = report.UsedMB
		attrs["generation"] = report.Generation
	}
	return attrs
}

func configureMonitor(dir string, sampler *sessionpressure.Sampler, store *sessionpressure.TelemetryStore, policy sessionpressure.Policy, workCoordinator *sessionpressure.WorkCoordinator, starts24h int) *sessionpressure.Monitor {
	monitor := sessionpressure.NewMonitor(sampler, store, policy)
	monitor.DiskObserver = sessionpressure.NewDiskWriteObserver(dir, policy.DiskWrite)
	monitor.DiskNotifier = notifyDiskWriteAlert
	// Policy validation keeps the stall limit positive, so the probe always runs.
	stall := policy.Thresholds.FsyncStallMS
	monitor.FsyncProbe = sessionpressure.NewFsyncProbe(dir, time.Duration(stall*float64(time.Millisecond)))
	monitor.FsyncStallNotifier = recordFsyncStall
	monitor.FsyncHourNotifier = func(hour sessionpressure.FsyncHour) error { return recordFsyncHour(hour, stall) }
	monitor.WorkCoordinator = workCoordinator
	monitor.QueueStallNotifier = notifyQueueStall
	if monitor.ProcessGuard != nil {
		monitor.ProcessGuard.Notify = notifyProcessIncident
	}
	monitor.ResidentStarts24h = starts24h
	monitor.EnforceBrowsers = true
	monitor.Cleaner = commandResourceCleaner{
		dir: dir, controlBinary: os.Getenv(sessionpressure.ControlBinaryEnv),
		controlDigest: os.Getenv(sessionpressure.ControlBinaryDigestEnv), pressurePolicy: policy,
	}
	return monitor
}

func run(ctx context.Context) error {
	dir, err := sessionpressure.DataDir()
	if err != nil {
		return err
	}
	releaseAuthority, err := sessionpressure.AcquireResidentAuthority(dir)
	if err != nil {
		return err
	}
	defer releaseAuthority()
	sampler := sessionpressure.NewResidentSampler()
	probeCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	physicalMB, err := sampler.PhysicalMemoryMB(probeCtx)
	cancel()
	if err != nil {
		return err
	}
	policy, persisted, err := sessionpressure.LoadPolicy(sessionpressure.PolicyPath(dir), physicalMB)
	if err != nil {
		return err
	}
	if !persisted {
		return fmt.Errorf("policy is not initialized; run session-pressure policy init")
	}
	workCoordinator := sessionpressure.NewWorkCoordinator(dir, policy.WorkLimits)
	sampler.WithWorkCoordinator(workCoordinator)
	lifecycle, recoveryHint, err := sessionpressure.StartLifecycle(dir, os.Getpid(), time.Now)
	if err != nil {
		return err
	}
	if recoveryHint != nil {
		if err := notifyRecoveryHint(*recoveryHint); err != nil {
			// Recovery evidence remains durable in recovery-hint.json. Notification
			// delivery is best-effort and must not prevent the pressure authority
			// from protecting a host during login or a crash-loop restart.
			fmt.Fprintln(os.Stderr, "session-pressure-helper: queue recovery notification:", err)
		}
	}
	defer func() {
		if err := lifecycle.MarkClean(); err != nil {
			fmt.Fprintln(os.Stderr, "session-pressure-helper: mark clean shutdown:", err)
		}
	}()
	store := sessionpressure.NewTelemetryStore(dir)
	startedAt := time.Now().UTC()
	if err := store.AppendEvent(sessionpressure.TelemetryEvent{Timestamp: startedAt, Event: "resident_started"}); err != nil {
		fmt.Fprintln(os.Stderr, "session-pressure-helper: persist resident start:", err)
	}
	starts24h := 0
	if events, err := store.ReadEvents(10_000, startedAt.Add(-24*time.Hour)); err == nil {
		for _, event := range events {
			if event.Event == "resident_started" {
				starts24h++
			}
		}
	}
	defer func() {
		if err := store.AppendEvent(sessionpressure.TelemetryEvent{Timestamp: time.Now().UTC(), Event: "resident_stopped"}); err != nil {
			fmt.Fprintln(os.Stderr, "session-pressure-helper: persist resident stop:", err)
		}
	}()
	monitor := configureMonitor(dir, sampler, store, policy, workCoordinator, starts24h)
	stopProfiles := startCPUProfiles(ctx, dir, 2*time.Second)
	defer stopProfiles()
	if err := monitor.Run(ctx); !errors.Is(err, sessionpressure.ErrPolicyChanged) {
		return err
	}
	// A planned stop: launchd starts the replacement with the new policy.
	return nil
}

func notifyRecoveryHint(hint sessionpressure.RecoveryHint) error {
	return notifyinbox.Append(notifyinbox.Path(os.Getenv("HOME"), ""), notifyinbox.Toast{
		Title:          "Session recovery may be available",
		Body:           "The previous pressure monitor did not shut down cleanly. Open the recovery hint to inspect resumable sessions.",
		Severity:       "warning",
		Source:         "session-pressure-helper",
		Seconds:        "12",
		ExecuteCommand: hint.RecoveryCommand,
	}, time.Now)
}

func notifyDiskWriteAlert(alert sessionpressure.DiskWriteAlert) error {
	body := fmt.Sprintf("Sustained internal SSD writes are %.1fx the learned baseline over 15 minutes.", alert.Ratio)
	if alert.BurstBytes > 0 {
		body = fmt.Sprintf("Internal SSD writes reached 1 GiB in one minute (%.1f GiB measured). Open Disk Writes to investigate.", float64(alert.BurstBytes)/float64(uint64(1)<<30))
	}
	if alert.TopWriter != "" {
		body += " Likely contributor: " + alert.TopWriter + "."
	}
	return notifyinbox.Append(notifyinbox.Path(os.Getenv("HOME"), ""), notifyinbox.Toast{
		Title:          "Unusual disk writes detected",
		Body:           body,
		Severity:       "warning",
		Source:         "session-pressure-helper",
		Seconds:        "12",
		ExecuteCommand: "/usr/bin/open ndev-pressure://disk-writes",
	}, time.Now)
}

// notifyQueueStall raises one toast per stall episode (work queue v2 slice 5).
// recordFsyncStall exports one fsync stall latch transition to the product
// telemetry source. The resident event in the session-pressure store is the
// durable record; this row makes the episode visible to ndev telemetry.
func recordFsyncStall(transition sessionpressure.FsyncStallTransition) error {
	return telemetry.RecordResidentEvent(telemetry.FsyncStallEvent, time.Now(), map[string]any{
		"state": transition.State, "resumed": transition.Resumed,
		"episode_seconds": transition.EpisodeSeconds, "worst_ms": transition.WorstMS,
		"fsync_p99_ms": transition.P99MS, "fsync_max_ms": transition.MaxMS,
		"fsync_slow_samples": transition.SlowSamples, "fsync_samples": transition.Samples,
		"coordinated_leases": transition.CoordinatedLeases,
	})
}

// recordFsyncHour exports the fsync probe summary since the last drain.
func recordFsyncHour(hour sessionpressure.FsyncHour, stallMS float64) error {
	at := hour.From
	if at.IsZero() {
		at = time.Now()
	}
	return telemetry.RecordResidentEvent(telemetry.FsyncLatencyEvent, at, map[string]any{
		"samples": hour.Samples, "failures": hour.Failures,
		"p50_ms": hour.P50MS, "p99_ms": hour.P99MS, "max_ms": hour.MaxMS,
		"slow_samples": hour.SlowSamples, "stall_limit_ms": stallMS,
	})
}

func notifyQueueStall(stall sessionpressure.QueueStall) error {
	body := fmt.Sprintf("Work queue idle for %ds: %d of %d capacity used while a %s waiter (weight %d) fits. Selector: %s.",
		stall.DurationMS/1000, stall.Used, stall.EffectiveCapacity, stall.Class, stall.Weight, stall.DecisionReason)
	return notifyinbox.Append(notifyinbox.Path(os.Getenv("HOME"), ""), notifyinbox.Toast{
		Title:          "Work queue stalled",
		Body:           body,
		Severity:       "warning",
		Source:         "session-pressure-helper",
		Seconds:        "12",
		ExecuteCommand: "/usr/bin/open ndev-pressure://work",
	}, time.Now)
}

func fatal(err error) {
	fmt.Fprintln(os.Stderr, "session-pressure-helper:", err)
	os.Exit(1)
}
