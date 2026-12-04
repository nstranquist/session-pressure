package sessionpressurecmd

import (
	"context"
	"fmt"
	"os"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/nstranquist/session-pressure/internal/telemetry"
	"github.com/nstranquist/session-pressure/sessionpressure"
)

var sessionPressureWorkHelp = fmt.Sprintf(`Usage: session-pressure [--json] work <subcommand>

Coordinate CPU-heavy work with one weighted capacity shared across classes.
Dead-owner leases are pruned automatically; command lines are never persisted.
bounded-lookahead-v1 gives a capacity-sized queue head an immediate drain
reservation. Other blocked heads admit at most %d younger operations or wait
%s after the first bypass before protection.
Prefer express-test/express-build for package-scoped work (default when --class
is omitted and the command is a recognized toolchain shape). Full test/build is
for multi-package / recursive suites; package-scoped full requests demote, and
express requests for ./... promote. Default benchmark leaves residual capacity
for express work; use --class benchmark-exclusive or --class benchmark
--exclusive for clean-host evidence. Eligible Go express jobs singleflight
identical full-argv digests and reuse a short-lived successful exit only while
source and declared artifacts still verify. Evaluate compares it with FIFO
and an oldest-feasible floor, then applies a separate selector overhead gate.

Subcommands:
  status
  headroom                         Memory headroom and peak RSS history (shadow admission input)
  headroom --replay [days]         Score the memory predictor against recent runs
  placement [--window D] [--no-runners]  Placer decisions, remote runs, stall, waiter ETAs, runner slots
  history [--since DURATION] [--limit N] [--class CLASS] [--event EVENT] [--operation-id ID] [--full]
  stats [--since DURATION] [--full]
  report [--since DURATION] [--full]
  evaluate [--since DURATION]     Replay defaults to 24h; use 168h for seven days
  override (--operation-id <ID> [--operation-id <ID>...] | --all | --clear) --confirm
  inspect --operation-id ID        Live process/origin/stall brief (argv is not persisted)
  cancel --operation-id ID --confirm  Signal the live lease tree and release the lease
  reschedule --operation-id ID --confirm  Cancel a scheduled lease, then ndev schedule run-now
  handoff --operation-id ID        Write an operator brief for an interactive agent
  run [--class <express-test|express-build|test|build|install|emulator|browser|heavy|benchmark|benchmark-exclusive|reclaim>] [--workload ID] [--cohort warm|cold|cached|fixture|live] [--profile-go-test] [--exclusive] [--no-reuse] [--priority] [--placement auto|local|remote --placement-reason SLUG] [--wait DURATION] [--progress <human|jsonl|quiet>] -- COMMAND [ARGS...]
  batch --file <MANIFEST.json|-> [--wait DURATION] [--progress <human|jsonl|quiet>]

Batch manifests use strict schema_version 1 argv steps and hold one lease across
the whole finite sequence. Optional successful reuse requires declared source,
environment, toolchain, and external-state boundaries; receipts replay only a
successful exit status, never stdout or stderr.

work run exits with the wrapped command's status, so the number alone cannot
say whether a 2 is the command's result or a session-pressure usage error. A
wrapper that needs to know creates an empty 0600 file and passes its absolute
path in SESSION_PRESSURE_WORK_EXIT_REPORT. work run fills it with
{"schema_version":1,"source":"child"|"session_pressure","exit_code":N}, never
creates or follows it, and hides the variable from the wrapped command.

A fast lane admits light, short work at CPU-red instead of latching it: the class
weight must fit the fast-lane ceiling and the free weighted capacity, and measured
class p95 runtime must be under the runtime ceiling. It fails closed without
calibration or coordinated-work CPU attribution, never applies to memory, swap, or
storage pressure, and never raises the weighted ceiling. Disable it with
fast_lane_enabled: false in work_limits.
At CPU or memory warning, the coordinator stays active but new admissions use
warning_capacity (half the normal capacity by default). Existing leases are never
preempted; they drain while excess arrivals remain visible as admission_holds.
Work parked at the host-pressure gate before it reaches the queue appears in
work status as admission_holds with held_for_ms, so a blocked process is never
invisible next to an empty queue.

The default wait is 10m and covers singleflight, red host pressure, and shared capacity.
Use --wait 0 to fail immediately when either gate is closed.
Use --no-reuse to force a real execution and record the disabled reuse decision.
Use --placement local --placement-reason SLUG only for work that is correct on this Mac alone
(a darwin cgo producer, Mac-local module files). It skips remote routing and keeps local admission;
the default auto placement rejects ineligible Go work while remote routing is enabled.
Use --placement remote to require remote execution. Disabled routing and unsupported
commands fail before local admission; this option never falls back to the Mac.
On macOS, test and express-test runs get TMPDIR on a RAM disk, a directory that
is removed when the run ends, and GOTMPDIR is removed so that Go temp files go
there too. A run keeps its own TMPDIR and GOTMPDIR when the caller set either one
to a directory that is not a system temp directory, while the swap thrash latch
is set, or with SESSION_PRESSURE_TEST_TMPDIR=inherit.
work_limits.test_tmpdir "inherit" turns the RAM disk off for the host.
Use --priority for an audited agent self-priority request. It appends behind any
operator-pinned sequence. By default it changes queue order only. If
work_limits.allow_override_beyond_capacity is enabled, priority and operator
overrides may exceed weighted capacity. They never bypass host-pressure or
storage admission, preempt active leases, or replace the operator's order.
Override is a one-shot queue-priority mutation. It runs the selected live waiters
next, in the order given, subject to that same capacity policy and host-pressure
admission. Repeat --operation-id to pin an explicit order, or use --all to
pin every waiter in current queue order; each entry inherits the head
reservation as its predecessor acquires. A later override replaces the whole
pinned sequence rather than adding to it, and --clear releases it so the queue
returns to ordinary policy without disturbing active leases.
`, sessionpressure.WorkMaximumBypasses, sessionpressure.WorkReservationAge)

var pressureWorkAdmissionRetryInterval = sessionpressure.WorkAdmissionRetryInterval
var execPressureWorkHelper = syscall.Exec
var pressureWorkCommandFactory sessionpressure.WorkCommandFactory
var resolvePressureWorkHelper = func() (string, error) {
	dir, err := sessionpressure.DataDir()
	if err != nil {
		return "", err
	}
	repair, err := sessionpressure.RepairInstalledArtifactModes(dir)
	if err != nil {
		return "", err
	}
	if repair.Repaired {
		fmt.Fprintf(os.Stderr, "session-pressure: restored guard helper modes (helper %04o to 0555, directory %04o to 0700)\n", repair.FileModeBefore, repair.DirModeBefore)
		_ = telemetry.RecordWorkRunEvent(telemetry.ArtifactRepairEvent, time.Now(), artifactRepairAttrs(repair))
	}
	artifact, err := sessionpressure.VerifyInstalledArtifact(dir)
	if err != nil {
		return "", err
	}
	return artifact.Path, nil
}

// artifactRepairAttrs records the modes found as octal digits (0755 is 755),
// so a row reads the same as ls output. They are numbers, not paths.
func artifactRepairAttrs(repair sessionpressure.ArtifactModeRepair) map[string]any {
	octal := func(mode os.FileMode) int64 {
		value, _ := strconv.ParseInt(strconv.FormatUint(uint64(mode.Perm()), 8), 10, 64)
		return value
	}
	return map[string]any{"file_mode_before": octal(repair.FileModeBefore), "dir_mode_before": octal(repair.DirModeBefore)}
}

type pressureWorkRunOptions struct {
	workload      string
	cohort        string
	profileGoTest bool
	class         sessionpressure.WorkClass
	wait          time.Duration
	progress      sessionpressure.WorkProgressMode
	command       []string
	noReuse       bool
	priority      bool
	// Placement must survive this adapter, or a declared local run
	// would silently become auto placement.
	placement       sessionpressure.WorkPlacement
	placementReason string
}

func parsePressureWorkRunArgs(args []string) (pressureWorkRunOptions, error) {
	options, err := sessionpressure.ParseWorkRunArgs(args)
	if err != nil {
		return pressureWorkRunOptions{}, err
	}
	return pressureWorkRunOptions{workload: options.Workload, cohort: options.Cohort, profileGoTest: options.ProfileGoTest, class: options.Class, wait: options.Wait, progress: options.Progress, command: options.Command, noReuse: options.NoReuse, priority: options.Priority, placement: options.Placement, placementReason: options.PlacementReason}, nil
}

func cmdSessionPressureWork(g *Flags, args []string) int {
	sub := "status"
	if len(args) > 0 {
		sub = args[0]
		args = args[1:]
	}
	if sub == "help" || sub == "--help" || sub == "-h" {
		fmt.Print(sessionPressureWorkHelp)
		return 0
	}
	if sub == "run" {
		// Child flags after -- belong to the child, including --help.
		for _, arg := range args {
			if arg == "--" {
				break
			}
			if arg == "--help" || arg == "-h" {
				fmt.Print(sessionPressureWorkHelp)
				return 0
			}
		}
		if g != nil && g.JSON {
			return sessionpressure.ReportOwnWorkExit(sessionPressureError("work run does not accept --json because the child owns stdout; use work status for JSON", 2))
		}
		if _, err := sessionpressure.ParseWorkRunArgs(args); err != nil {
			return sessionpressure.ReportOwnWorkExit(sessionPressureError(err.Error(), 2))
		}
		// The helper replaces this process; a return is a failure to start it.
		return sessionpressure.ReportOwnWorkExit(runPressureWorkHelper(args))
	}
	if sub == "batch" {
		if g != nil && g.JSON {
			return sessionPressureError("work batch does not accept --json because batch steps own stdout; use --progress jsonl for lifecycle progress", 2)
		}
		if _, err := sessionpressure.ParseWorkBatchArgs(args); err != nil {
			return sessionPressureError(err.Error(), 2)
		}
		return runPressureWorkHelperMode("work-batch", args)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	runtime, err := loadPressureRuntime(ctx)
	cancel()
	if err != nil {
		return sessionPressureError(err.Error(), 1)
	}
	coordinator := sessionpressure.NewWorkCoordinator(runtime.dir, runtime.policy.WorkLimits)
	switch sub {
	case "status":
		if len(args) != 0 {
			return sessionPressureError("work status accepts no arguments", 2)
		}
		statusCtx, statusCancel := context.WithTimeout(context.Background(), 5*time.Second)
		status, err := coordinator.Status(statusCtx)
		statusCancel()
		if err != nil {
			return sessionPressureError(err.Error(), 1)
		}
		payload := map[string]any{"ok": true, "action": "work.status", "work": status}
		text := pressureWorkStatusText(status)
		return emitPressure(g, payload, text, 0)
	case "headroom":
		if len(args) >= 1 && args[0] == "--replay" {
			days := 3
			if len(args) == 2 {
				parsed, err := strconv.Atoi(args[1])
				if err != nil || parsed < 1 || parsed > 30 {
					return sessionPressureError("work headroom --replay [days 1-30]", 2)
				}
				days = parsed
			} else if len(args) > 2 {
				return sessionPressureError("work headroom --replay [days 1-30]", 2)
			}
			replay, err := sessionpressure.ReadHeadroomReplay(runtime.dir, days, time.Now())
			if err != nil {
				return sessionPressureError(err.Error(), 1)
			}
			text := fmt.Sprintf("Headroom predictor %s over %d tree-measured runs (last %d days): %.1f%% under-predicted, %d by more than %d MB; mean predicted %d MB, mean actual %d MB.\n",
				replay.Rule, replay.Runs, days, replay.MissPercent, replay.BigMisses, replay.BigMissMB, replay.MeanPredictedMB, replay.MeanActualMB)
			return emitPressure(g, map[string]any{"ok": true, "action": "work.headroom.replay", "replay": replay}, text, 0)
		}
		if len(args) != 0 {
			return sessionPressureError("work headroom accepts no arguments or --replay [days]", 2)
		}
		headroomCtx, headroomCancel := context.WithTimeout(context.Background(), 5*time.Second)
		headroom, err := sessionpressure.ReadMemoryHeadroom(headroomCtx, runtime.dir, coordinator, time.Now())
		headroomCancel()
		if err != nil {
			return sessionPressureError(err.Error(), 1)
		}
		mode := runtime.policy.WorkLimits.MemoryAdmission
		if mode == "" {
			mode = sessionpressure.MemoryAdmissionShadow
		}
		payload := map[string]any{"ok": true, "action": "work.headroom", "headroom": headroom, "memory_admission": mode}
		return emitPressure(g, payload, pressureWorkHeadroomText(headroom), 0)
	case "placement":
		window, probeRunners := 6*time.Hour, true
		for i := 0; i < len(args); i++ {
			switch {
			case args[i] == "--no-runners":
				probeRunners = false
			case args[i] == "--window" && i+1 < len(args):
				parsed, err := parseHumanDuration(args[i+1])
				if err != nil || parsed <= 0 || parsed > 7*24*time.Hour {
					return sessionPressureError("work placement --window must be a duration up to 7d (168h)", 2)
				}
				window = parsed
				i++
			default:
				return sessionPressureError("usage: work placement [--window D] [--no-runners]", 2)
			}
		}
		statusCtx, statusCancel := context.WithTimeout(context.Background(), 5*time.Second)
		status, _ := coordinator.StatusSnapshot(statusCtx)
		statusCancel()
		probeCtx, probeCancel := context.WithTimeout(context.Background(), 8*time.Second)
		report := sessionpressure.BuildPlacementReport(probeCtx, runtime.dir, status, window, probeRunners, nil, time.Now())
		probeCancel()
		payload := map[string]any{"ok": true, "action": "work.placement", "placement": report}
		return emitPressure(g, payload, pressureWorkPlacementText(report), 0)
	case "override":
		return cmdSessionPressureWorkOverride(g, coordinator, args)
	case "inspect":
		return cmdSessionPressureWorkInspect(g, coordinator, args)
	case "cancel":
		return cmdSessionPressureWorkCancel(g, coordinator, args)
	case "reschedule":
		return cmdSessionPressureWorkReschedule(g, coordinator, args)
	case "handoff":
		return cmdSessionPressureWorkHandoff(g, coordinator, args)
	case "history":
		return cmdSessionPressureWorkHistory(g, runtime.dir, args)
	case "stats":
		return cmdSessionPressureWorkStats(g, runtime.dir, runtime.policy, args)
	case "report":
		return cmdSessionPressureWorkReport(g, runtime.dir, runtime.policy, args)
	case "evaluate":
		window := 24 * time.Hour
		if len(args) > 0 {
			if len(args) != 2 || args[0] != "--since" {
				return sessionPressureError("work evaluate accepts only --since DURATION (for example, 7d or 168h)", 2)
			}
			var err error
			window, err = parseHumanDuration(args[1])
			if err != nil || window <= 0 {
				return sessionPressureError("work evaluate --since must be a positive duration such as 24h, 7d, or 1w", 2)
			}
		}
		since := time.Now().Add(-window)
		report := sessionpressure.EvaluateWorkSystem(runtime.policy)
		events, diagnostics, replayErr := sessionpressure.NewWorkEventStore(runtime.dir).ReadWithDiagnostics(sessionpressure.WorkEventFilter{Since: since})
		if replayErr != nil {
			return sessionPressureError("read work events for replay: "+replayErr.Error(), 1)
		}
		replay := sessionpressure.ReplayWorkEvents(events, runtime.policy.WorkLimits)
		replay.ApplySelectorBenchmark(report.SelectorBenchmark)
		if telemetry, err := sessionpressure.NewTelemetryStore(runtime.dir).ReadEvents(200_000, since); err == nil {
			stalls := sessionpressure.ReplayQueueStalls(events, sessionpressure.LevelTimeline(telemetry), runtime.policy.WorkLimits, sessionpressure.QueueStallThreshold)
			replay.QueueStalls = &stalls
			// The resource-headroom candidate is scored here, in
			// the same window. It is evidence only: it does not change
			// PromotionReady, which describes the scheduler candidate.
			resource := sessionpressure.ReadResourceReplay(runtime.dir, events, telemetry, runtime.policy.WorkLimits, since)
			replay.ResourceHeadroom = &resource
			if stalls.Episodes > 0 {
				replay.ReviewSignals = append(replay.ReviewSignals, fmt.Sprintf("queue stalls: %d episodes, %.0f s idle beyond the %.0f s threshold, longest %.0f s", stalls.Episodes, stalls.StallSeconds, stalls.ThresholdSeconds, stalls.LongestStallSeconds))
			}
		}
		report.Replay = &replay
		if !replay.PromotionReady {
			report.OK = false
			report.ReviewSignals = append(report.ReviewSignals, "live trace replay has not cleared every scheduler promotion gate")
		}
		payload := map[string]any{"ok": report.OK, "action": "work.evaluate", "since": since, "window": window.String(), "work_evaluation": report}
		addWorkEventDiagnostics(payload, diagnostics)
		text := fmt.Sprintf("work evaluation ok=%v scenarios=%d passed=%d failed=%d runtime=%s monitor_projection=%dB/day total_projection=%dB/day max_work_event=%dB\n", report.OK, report.ScenarioCount, report.Passed, report.Failed, time.Duration(report.RuntimeMilliseconds)*time.Millisecond, report.ProjectedMonitorBytesDay, report.ProjectedTelemetryBytesDay, report.MaximumWorkEventBytes)
		if replay.QueueStalls != nil {
			text += fmt.Sprintf("queue stalls: episodes=%d idle_beyond_threshold=%.0fs longest=%.0fs level_known=%.0fs\n", replay.QueueStalls.Episodes, replay.QueueStalls.StallSeconds, replay.QueueStalls.LongestStallSeconds, replay.QueueStalls.LevelKnownSeconds)
		}
		text += workEventDiagnosticsText(diagnostics)
		exit := 0
		if !report.OK {
			exit = 1
		}
		return emitPressure(g, payload, text, exit)
	default:
		return sessionPressureError("unknown work subcommand "+strconv.Quote(sub)+"; try: session-pressure work --help (status|run|batch|override|inspect|cancel|reschedule|handoff|history|stats|report|evaluate)", 2)
	}
}

func cmdSessionPressureWorkOverride(g *Flags, coordinator *sessionpressure.WorkCoordinator, args []string) int {
	operationIDs := []string{}
	confirmed := false
	all := false
	clear := false
	for index := 0; index < len(args); index++ {
		switch args[index] {
		case "--operation-id":
			index++
			if index >= len(args) || strings.TrimSpace(args[index]) == "" {
				return sessionPressureError("work override --operation-id requires a value", 2)
			}
			operationIDs = append(operationIDs, strings.TrimSpace(args[index]))
		case "--all":
			all = true
		case "--clear":
			clear = true
		case "--confirm":
			confirmed = true
		default:
			return sessionPressureError("unknown work override argument "+strconv.Quote(args[index]), 2)
		}
	}
	if clear && (all || len(operationIDs) > 0) {
		return sessionPressureError("work override --clear releases the whole pinned sequence and takes no --all or --operation-id", 2)
	}
	if all && len(operationIDs) > 0 {
		return sessionPressureError("work override takes either --all or explicit --operation-id values, not both", 2)
	}
	if !clear && !all && len(operationIDs) == 0 {
		return sessionPressureError("work override requires --operation-id from the current work status, --all to pin the whole queue, or --clear to release it", 2)
	}
	if !confirmed {
		return sessionPressureError("work override requires --confirm; it changes queue priority and follows the configured capacity policy and host-pressure admission", 2)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	var results []sessionpressure.WorkOverrideResult
	var status sessionpressure.WorkStatus
	var err error
	switch {
	case clear:
		results, status, err = coordinator.ClearWaiterOverride(ctx)
	case all:
		results, status, err = coordinator.OverrideAllWaiters(ctx)
	default:
		results, status, err = coordinator.OverrideWaiters(ctx, operationIDs)
	}
	cancel()
	if err != nil {
		return sessionPressureError(err.Error(), 1)
	}
	if len(results) == 0 {
		return sessionPressureError("work override matched no queued operation", 1)
	}
	if clear {
		payload := map[string]any{
			"ok": true, "action": "work.override", "cleared": true,
			"overrides": results, "pinned": 0, "work": status,
		}
		var text strings.Builder
		fmt.Fprintf(&text, "work override cleared=%d; the queue returns to %s policy and active leases keep running\n", len(results), status.SchedulingPolicy)
		return emitPressure(g, payload, text.String(), 0)
	}
	head := results[0]
	payload := map[string]any{
		"ok": true, "action": "work.override",
		// `override` stays the active head so existing single-override readers
		// keep working; `overrides` carries the whole confirmed sequence.
		"override": head, "overrides": results, "pinned": len(results), "work": status,
	}
	var text strings.Builder
	fmt.Fprintf(&text, "work override pinned=%d head=%s class=%s previous_position=%d already_requested=%v; pinned tasks run in this order as pressure and capacity gates open\n", len(results), head.OperationID, head.Class, head.PreviousPosition, head.AlreadyRequested)
	for _, result := range results[1:] {
		fmt.Fprintf(&text, "  #%d %s class=%s weight=%d previous_position=%d\n", result.OverridePosition, result.OperationID, result.Class, result.Weight, result.PreviousPosition)
	}
	return emitPressure(g, payload, text.String(), 0)
}

func parseWorkOperationID(args []string) (string, bool, error) {
	operationID := ""
	confirmed := false
	for index := 0; index < len(args); index++ {
		switch args[index] {
		case "--operation-id":
			index++
			if index >= len(args) || strings.TrimSpace(args[index]) == "" {
				return "", false, fmt.Errorf("work --operation-id requires a value")
			}
			operationID = strings.TrimSpace(args[index])
		case "--confirm":
			confirmed = true
		default:
			if strings.HasPrefix(args[index], "-") {
				return "", false, fmt.Errorf("unknown argument %s", args[index])
			}
			if operationID != "" {
				return "", false, fmt.Errorf("unexpected argument %s", args[index])
			}
			operationID = strings.TrimSpace(args[index])
		}
	}
	if operationID == "" {
		return "", false, fmt.Errorf("work requires --operation-id")
	}
	return operationID, confirmed, nil
}

func cmdSessionPressureWorkInspect(g *Flags, coordinator *sessionpressure.WorkCoordinator, args []string) int {
	operationID, _, err := parseWorkOperationID(args)
	if err != nil {
		return sessionPressureError(err.Error(), 2)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	report, err := sessionpressure.InspectWork(ctx, coordinator, operationID)
	cancel()
	if err != nil {
		exit := 1
		if strings.Contains(err.Error(), "must be a 32-character") {
			exit = 2
		}
		return sessionPressureError(err.Error(), exit)
	}
	return emitPressure(g, map[string]any{"ok": true, "action": "work.inspect", "inspect": report}, report.Summary+"\n", 0)
}

func cmdSessionPressureWorkCancel(g *Flags, coordinator *sessionpressure.WorkCoordinator, args []string) int {
	operationID, confirmed, err := parseWorkOperationID(args)
	if err != nil {
		return sessionPressureError(err.Error(), 2)
	}
	if !confirmed {
		return sessionPressureError("work cancel requires --confirm; it signals the live lease process tree", 2)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	result, err := sessionpressure.CancelWork(ctx, coordinator, operationID)
	cancel()
	if err != nil {
		return sessionPressureError(err.Error(), 1)
	}
	text := fmt.Sprintf("work cancel operation=%s signaled=%d used=%d/%d stall=%s\n", result.OperationID, len(result.SignaledPIDs), result.Work.Used, result.Work.Capacity, result.StallClass)
	return emitPressure(g, map[string]any{"ok": true, "action": "work.cancel", "cancel": result}, text, 0)
}

func cmdSessionPressureWorkReschedule(g *Flags, coordinator *sessionpressure.WorkCoordinator, args []string) int {
	operationID, confirmed, err := parseWorkOperationID(args)
	if err != nil {
		return sessionPressureError(err.Error(), 2)
	}
	if !confirmed {
		return sessionPressureError("work reschedule requires --confirm; it cancels the lease then runs the schedule now", 2)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	result, err := sessionpressure.RescheduleWork(ctx, coordinator, operationID)
	cancel()
	if err != nil {
		exit := 1
		if strings.Contains(err.Error(), "requires a scheduled origin") {
			exit = 2
		}
		if result != nil {
			_ = emitPressure(g, result, err.Error()+"\n", exit)
			return exit
		}
		return sessionPressureError(err.Error(), exit)
	}
	return emitPressure(g, result, fmt.Sprintf("work reschedule operation=%s schedule=%v\n", operationID, result["schedule_id"]), 0)
}

func cmdSessionPressureWorkHandoff(g *Flags, coordinator *sessionpressure.WorkCoordinator, args []string) int {
	operationID, _, err := parseWorkOperationID(args)
	if err != nil {
		return sessionPressureError(err.Error(), 2)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	result, err := sessionpressure.HandoffWork(ctx, coordinator, operationID)
	cancel()
	if err != nil {
		return sessionPressureError(err.Error(), 1)
	}
	return emitPressure(g, map[string]any{"ok": true, "action": "work.handoff", "handoff": result}, result.Path+"\n", 0)
}

func pressureWorkStatusText(status sessionpressure.WorkStatus) string {
	reviewCount := 0
	for _, lease := range status.Leases {
		if lease.Review {
			reviewCount++
		}
	}
	var text strings.Builder
	fmt.Fprintf(&text, "admission=%s ", status.Admission)
	fmt.Fprintf(&text, "capacity=%d used=%d available=%d leases=%d queue=%d held=%d review_leases=%d pruned_leases=%d pruned_waiters=%d state=%s\n", status.Capacity, status.Used, status.Available, len(status.Leases), status.QueueDepth, status.AdmissionHoldCount, reviewCount, status.Pruned, status.PrunedWaiters, status.StatePath)
	if status.ParkedWeight > 0 {
		fmt.Fprintf(&text, "  parked_weight=%d (idle leased groups hold no capacity until they work again)\n", status.ParkedWeight)
	}
	for _, lease := range status.Leases {
		if lease.Parked && lease.ParkedAt != nil {
			fmt.Fprintf(&text, "  parked class=%s weight=%d idle_for=%s pid=%d\n", lease.Class, lease.Weight, time.Since(*lease.ParkedAt).Round(time.Second), lease.PID)
		}
		if !lease.Review {
			continue
		}
		fmt.Fprintf(&text, "  review class=%s weight=%d age=%s reason=%s\n", lease.Class, lease.Weight, (time.Duration(lease.AgeMS) * time.Millisecond).Round(time.Second), lease.ReviewReason)
	}
	// Held work is blocked before it ever reaches the queue, so it would
	// otherwise be invisible next to an empty queue and idle capacity.
	for _, hold := range status.AdmissionHolds {
		fmt.Fprintf(&text, "  held class=%s weight=%d for=%s dimension=%s reason=%s\n",
			hold.Class, hold.Weight, (time.Duration(hold.HeldForMS) * time.Millisecond).Round(time.Second), hold.Dimension, hold.Reason)
	}
	if latch := status.AdmissionLatch; latch != nil && latch.Latched {
		fmt.Fprintf(&text, "  latch=engaged dimension=%s recovery=%d/%d reason=%s\n",
			latch.Dimension, latch.RecoverySamples, latch.ReleaseRequired, latch.Reason)
	}
	return text.String()
}

func cmdSessionPressureWorkHistory(g *Flags, dir string, args []string) int {
	// Agent-safe default: 20 decision-grade rows. Operators raise --limit or pass
	// --full for digests, shadow selector fields, and coordinated-work forensics.
	filter := sessionpressure.WorkEventFilter{Since: time.Now().Add(-24 * time.Hour), Limit: 20}
	full := false
	for index := 0; index < len(args); index++ {
		switch args[index] {
		case "--full":
			if full {
				return sessionPressureError("work history accepts --full only once", 2)
			}
			full = true
		case "--since":
			index++
			if index >= len(args) {
				return sessionPressureError("work history --since requires a duration", 2)
			}
			duration, err := parseHumanDuration(args[index])
			if err != nil || duration <= 0 {
				return sessionPressureError("work history --since must be a positive duration such as 24h, 7d, or 1w", 2)
			}
			filter.Since = time.Now().Add(-duration)
		case "--limit":
			index++
			if index >= len(args) {
				return sessionPressureError("work history --limit requires an integer", 2)
			}
			value, err := strconv.Atoi(args[index])
			if err != nil || value < 1 || value > 10000 {
				return sessionPressureError("work history --limit must be between 1 and 10000", 2)
			}
			filter.Limit = value
		case "--class":
			index++
			if index >= len(args) {
				return sessionPressureError("work history --class requires a class", 2)
			}
			class, err := sessionpressure.ParseWorkClass(args[index])
			if err != nil {
				return sessionPressureError(err.Error(), 2)
			}
			filter.Class = class
		case "--event":
			index++
			if index >= len(args) {
				return sessionPressureError("work history --event requires an event", 2)
			}
			eventType, err := sessionpressure.ParseWorkEventType(args[index])
			if err != nil {
				return sessionPressureError(err.Error(), 2)
			}
			filter.Event = eventType
		case "--operation-id":
			index++
			if index >= len(args) {
				return sessionPressureError("work history --operation-id requires a value", 2)
			}
			filter.OperationID = strings.TrimSpace(args[index])
		default:
			return sessionPressureError("unknown work history argument "+strconv.Quote(args[index]), 2)
		}
	}
	events, diagnostics, err := sessionpressure.NewWorkEventStore(dir).ReadWithDiagnostics(filter)
	if err != nil {
		return sessionPressureError(err.Error(), 1)
	}
	payload := map[string]any{
		"ok": true, "action": "work.history", "output_scope": "compact",
		"work_event_count": len(events), "since": filter.Since.UTC(),
		"work_events": sessionpressure.CompactWorkEvents(events),
	}
	if full {
		payload["output_scope"] = "full"
		payload["work_events"] = events
	}
	addWorkEventDiagnostics(payload, diagnostics)
	if g != nil && g.JSON {
		return emitPressure(g, payload, "", 0)
	}
	printWorkEventDiagnostics(diagnostics)
	for _, event := range events {
		fmt.Printf("%s\t%s\t%s\top=%s\tlease=%s\tblocker=%s\tqueue=%d/%d\tcapacity=%d/%d\tpressure=%s/%s\treason=%q\twait=%s\truntime=%s\toutcome=%s\n",
			event.Timestamp.Local().Format(time.RFC3339), event.Event, event.Class, event.OperationID, event.LeaseID, event.Blocker,
			event.QueuePosition, event.QueueDepth, event.Used, event.Capacity, event.PressureLevel, event.PressureDimension,
			event.PressureReason, time.Duration(event.WaitMilliseconds)*time.Millisecond, time.Duration(event.RuntimeMillis)*time.Millisecond, event.Outcome)
	}
	return 0
}

func cmdSessionPressureWorkStats(g *Flags, dir string, policy sessionpressure.Policy, args []string) int {
	options, err := parseWorkSummaryArgs(args, "work stats")
	if err != nil {
		return sessionPressureError(err.Error(), 2)
	}
	events, diagnostics, err := sessionpressure.NewWorkEventStore(dir).ReadWithDiagnostics(sessionpressure.WorkEventFilter{Since: options.since})
	if err != nil {
		return sessionPressureError(err.Error(), 1)
	}
	stats := sessionpressure.SummarizeWorkEvents(events, options.since, time.Now())
	attachSwapThrashEpisodes(&stats, dir)
	// One source of truth: embed calibration ratios on stats when JSON.
	calibration := sessionpressure.BuildWorkCalibrationReport(events, options.since, time.Now().UTC())
	calibration.SuppressIfAlreadyApplied(policy)
	payload := map[string]any{"ok": true, "action": "work.stats", "output_scope": "compact", "work_stats": compactPressureWorkStats(stats)}
	if options.full {
		payload["output_scope"] = "full"
		payload["work_stats"] = stats
		payload["calibration"] = calibration
	}
	addWorkEventDiagnostics(payload, diagnostics)
	if g != nil && g.JSON {
		return emitPressure(g, payload, "", 0)
	}
	printWorkEventDiagnostics(diagnostics)
	fmt.Printf("operations=%d events=%d open=%d expired=%d cancelled=%d long_wait=%d cache_hits=%d cache_misses=%d singleflight_waits=%d cpu_deferrals=%d memory_deferrals=%d storage_deferrals=%d swap_deferrals=%d io_deferrals=%d slowdown_slo=%s slowdown_scope=%s target_p95=%.1f samples_required=%d evaluated=%d deferred=%d\n", stats.OperationCount, stats.EventCount, stats.OpenOperations, stats.ReviewSignals.ExpiredOwnerEvents, stats.ReviewSignals.CancelledOperations, stats.ReviewSignals.LongWaitOperations, stats.ReviewSignals.CacheHits, stats.ReviewSignals.CacheMisses, stats.ReviewSignals.SingleflightWaits, stats.ReviewSignals.CPUOnlyDeferrals, stats.ReviewSignals.MemoryDeferrals, stats.ReviewSignals.StorageDeferrals, stats.ReviewSignals.SwapDeferrals, stats.ReviewSignals.IODeferrals, stats.ServiceLevel.Status, stats.ServiceLevel.Scope, stats.ServiceLevel.TargetP95BoundedSlowdown, stats.ServiceLevel.SamplesRequired, stats.ServiceLevel.EvaluatedClasses, len(stats.ServiceLevel.DeferredClasses))
	for _, class := range stats.ByClass {
		fmt.Printf("  %-8s operations=%d completed=%d reused=%d failed=%d cancelled=%d expired=%d wait_p95=%s runtime_p95=%s\n", class.Class, class.Operations, class.Completed, class.Reused, class.Failed, class.Cancelled, class.Expired, time.Duration(class.Wait.P95MS)*time.Millisecond, time.Duration(class.Runtime.P95MS)*time.Millisecond)
	}
	fmt.Printf("calibration express_test_share=%.2f express_build_share=%.2f reuse_hits=%d wrapper_interrupts=%d retune=%s\n", calibration.ExpressTestShare, calibration.ExpressBuildShare, calibration.ReuseHits, calibration.WrapperInterruptOperations, calibration.ThresholdRetuneHint)
	printWaitAttribution(stats.WaitAttribution)
	printSwapDerateCost(stats.SwapDerate)
	printLeaseCPU(stats.LeaseCPU)
	return 0
}

// printLeaseCPU shows, per class, the cores leased commands kept busy against
// the cores their weight reserves. utilization well under 1 means the weight
// holds back other work that the host could run.
func printLeaseCPU(leaseCPU sessionpressure.WorkLeaseCPU) {
	if leaseCPU.Operations == 0 {
		fmt.Println("lease_cpu operations=0 (no terminal event with command CPU yet)")
		return
	}
	fmt.Printf("lease_cpu operations=%d\n", leaseCPU.Operations)
	for _, class := range leaseCPU.ByClass {
		utilization := "unknown"
		if class.ReservedCores > 0 {
			utilization = fmt.Sprintf("%.0f%%", class.Utilization*100)
		}
		fmt.Printf("  %-13s runs=%d weight=%d avg_cores=%.2f p50=%.2f p90=%.2f reserved_cores=%.2f utilization=%s peak_rss_p90=%.0fMB\n",
			class.Class, class.Operations, class.Weight, class.AvgCores, class.P50Cores, class.P90Cores, class.ReservedCores, utilization, class.PeakRSSMBP90)
	}
}

func printWaitAttribution(attribution sessionpressure.WorkWaitAttribution) {
	line := fmt.Sprintf("wait_attribution total=%s operations=%d dominant=%s swap_share=%.0f%%",
		(time.Duration(attribution.TotalMS) * time.Millisecond).Round(time.Second), attribution.Operations, attribution.Dominant, attribution.SwapShare*100)
	for index, cause := range attribution.ByCause {
		if index == 4 {
			break
		}
		line += fmt.Sprintf(" %s=%s(%.0f%%)", cause.Cause, (time.Duration(cause.WaitMS) * time.Millisecond).Round(time.Second), cause.Share*100)
	}
	fmt.Println(line)
	for _, burst := range attribution.LongWaitBursts {
		fmt.Printf("  long_wait_burst %s..%s operations=%d max_wait=%s dominant=%s\n",
			burst.Start.Local().Format("01-02 15:04"), burst.End.Local().Format("15:04"), burst.Operations,
			(time.Duration(burst.MaxWaitMS) * time.Millisecond).Round(time.Second), burst.Dominant)
	}
}

// attachSwapThrashEpisodes adds resident latch history to the derate cost.
// History is diagnostic: a read failure leaves the episodes out, it never
// fails the stats command.
func attachSwapThrashEpisodes(stats *sessionpressure.WorkStats, dir string) {
	episodes, err := sessionpressure.ReadSwapThrashEpisodes(dir, stats.Since, stats.GeneratedAt)
	if err != nil {
		return
	}
	stats.SwapDerate.AttachEpisodes(episodes)
}

func printSwapDerateCost(cost sessionpressure.WorkSwapDerateCost) {
	line := fmt.Sprintf("swap_derate verdict=%s deferred=%d external_bypasses=%d wait_total=%s wait_p95=%s wait_max=%s per_day=%.1fm budget=%.0fm/day,%s max",
		cost.Verdict, cost.DeferredOperations, cost.ExternalBypasses,
		time.Duration(cost.WaitTotalMS)*time.Millisecond, time.Duration(cost.Wait.P95MS)*time.Millisecond, time.Duration(cost.Wait.MaximumMS)*time.Millisecond,
		cost.WaitMinutesPerDay, cost.BudgetMinutesPerDay, time.Duration(cost.BudgetMaxWaitMS)*time.Millisecond)
	if episodes := cost.Episodes; episodes != nil {
		line += fmt.Sprintf(" episodes=%d open=%v external=%d latched=%s longest=%s",
			episodes.Count, episodes.Open, episodes.ExternalEpisodes,
			(time.Duration(episodes.LatchedSeconds) * time.Second).Round(time.Second), (time.Duration(episodes.LongestSeconds) * time.Second).Round(time.Second))
	}
	fmt.Println(line)
	if cost.Advice != "" {
		fmt.Println("  advice:", cost.Advice)
	}
	if cost.Note != "" {
		fmt.Println("  note:", cost.Note)
	}
}

func cmdSessionPressureWorkReport(g *Flags, dir string, policy sessionpressure.Policy, args []string) int {
	options, err := parseWorkSummaryArgs(args, "work report")
	if err != nil {
		return sessionPressureError(err.Error(), 2)
	}
	events, diagnostics, err := sessionpressure.NewWorkEventStore(dir).ReadWithDiagnostics(sessionpressure.WorkEventFilter{Since: options.since})
	if err != nil {
		return sessionPressureError(err.Error(), 1)
	}
	runtimeReport := sessionpressure.BuildWorkRuntimeReport(events)
	calibration := sessionpressure.BuildWorkCalibrationReport(events, options.since, time.Now().UTC())
	calibration.SuppressIfAlreadyApplied(policy)
	payload := map[string]any{"ok": true, "action": "work.report", "output_scope": "compact", "calibration": compactPressureWorkCalibration(calibration)}
	if options.full {
		payload["output_scope"] = "full"
		payload["calibration"] = calibration
	}
	runtimePayload := runtimeReport
	if !options.full && len(runtimePayload.LongRuns) > 20 {
		runtimePayload.LongRuns = runtimePayload.LongRuns[:20]
		runtimePayload.Truncated = true
	}
	payload["runtime"] = runtimePayload
	addWorkEventDiagnostics(payload, diagnostics)
	text := fmt.Sprintf(
		"work report operations=%d express_test=%d/%d share=%.2f express_build=%d/%d share=%.2f reuse_hits=%d cache_hits=%d cache_misses=%d wrapper_interrupts=%d\n  retune=%s\n",
		calibration.OperationCount,
		calibration.ExpressTestOps, calibration.ExpressTestOps+calibration.FullTestOps, calibration.ExpressTestShare,
		calibration.ExpressBuildOps, calibration.ExpressBuildOps+calibration.FullBuildOps, calibration.ExpressBuildShare,
		calibration.ReuseHits, calibration.CacheHits, calibration.CacheMisses, calibration.WrapperInterruptOperations, calibration.ThresholdRetuneHint,
	)
	if calibration.SuggestedPolicyProfile != "" {
		applyArgs := strings.TrimSpace(calibration.SuggestedPolicyProfile + " " + strings.Join(calibration.SuggestedPolicyProfileFlags, " "))
		text += fmt.Sprintf("  suggested_profile=%s reason=%s  # advisory only; try: session-pressure policy profile apply %s --dry-run\n",
			calibration.SuggestedPolicyProfile, calibration.SuggestedPolicyProfileReason, applyArgs)
	}
	for _, row := range runtimePayload.LongRuns {
		text += fmt.Sprintf("  slow op=%s workload=%s cohort=%s outcome=%s runtime=%s queue=%s pressure=%s budget_exceeded=%v\n", row.OperationID, row.Workload, row.Cohort, row.Outcome, time.Duration(row.RuntimeMS)*time.Millisecond, time.Duration(row.QueueMS)*time.Millisecond, time.Duration(row.PressureMS)*time.Millisecond, row.BudgetExceeded)
	}
	text += workEventDiagnosticsText(diagnostics)
	return emitPressure(g, payload, text, 0)
}

// addWorkEventDiagnostics keeps a tolerated skip visible in machine output. A
// silently shrinking population would read as "nothing happened" instead of
// "some history was unreadable".
func addWorkEventDiagnostics(payload map[string]any, diagnostics sessionpressure.WorkEventDiagnostics) {
	if payload == nil || !diagnostics.Degraded() {
		return
	}
	payload["skipped_operations"] = diagnostics.SkippedOperations
	payload["skipped_events"] = diagnostics.SkippedEvents
	if len(diagnostics.Reasons) > 0 {
		payload["skip_reasons"] = diagnostics.Reasons
	}
}

func workEventDiagnosticsText(diagnostics sessionpressure.WorkEventDiagnostics) string {
	if !diagnostics.Degraded() {
		return ""
	}
	text := fmt.Sprintf("  skipped_operations=%d skipped_events=%d  # unreadable lifecycles were excluded\n",
		diagnostics.SkippedOperations, diagnostics.SkippedEvents)
	for _, reason := range diagnostics.Reasons {
		text += fmt.Sprintf("    - %s\n", reason)
	}
	return text
}

func printWorkEventDiagnostics(diagnostics sessionpressure.WorkEventDiagnostics) {
	if text := workEventDiagnosticsText(diagnostics); text != "" {
		fmt.Fprint(os.Stderr, text)
	}
}

type workSummaryOptions struct {
	since time.Time
	full  bool
}

func parseWorkSummaryArgs(args []string, label string) (workSummaryOptions, error) {
	options := workSummaryOptions{since: time.Now().Add(-24 * time.Hour)}
	for len(args) > 0 {
		switch args[0] {
		case "--full":
			if options.full {
				return workSummaryOptions{}, fmt.Errorf("%s accepts --full only once", label)
			}
			options.full = true
			args = args[1:]
		case "--since":
			if len(args) < 2 {
				return workSummaryOptions{}, fmt.Errorf("%s --since requires a duration", label)
			}
			duration, err := parseHumanDuration(args[1])
			if err != nil || duration <= 0 {
				return workSummaryOptions{}, fmt.Errorf("%s --since must be a positive duration such as 24h, 7d, or 1w", label)
			}
			options.since = time.Now().Add(-duration)
			args = args[2:]
		default:
			return workSummaryOptions{}, fmt.Errorf("%s accepts only --since DURATION and --full", label)
		}
	}
	return options, nil
}

func compactPressureWorkStats(stats sessionpressure.WorkStats) sessionpressure.WorkStats {
	active := make([]sessionpressure.WorkClassStats, 0, len(stats.ByClass))
	for _, class := range stats.ByClass {
		if class.Operations > 0 {
			active = append(active, class)
		}
	}
	stats.ByClass = active
	stats.CalibrationCohorts = []sessionpressure.WorkCalibrationCohort{}
	stats.ServiceLevel.EvaluatedSamples = []sessionpressure.WorkClassSLOSample{}
	stats.ServiceLevel.DeferredClasses = []sessionpressure.WorkClassSLOSample{}
	stats.ServiceLevel.Breaches = []sessionpressure.WorkClassSLOBreach{}
	stats.PressureConditionedServiceLevel.EvaluatedSamples = []sessionpressure.WorkClassSLOSample{}
	stats.PressureConditionedServiceLevel.DeferredClasses = []sessionpressure.WorkClassSLOSample{}
	stats.PressureConditionedServiceLevel.Breaches = []sessionpressure.WorkClassSLOBreach{}
	stats.PressureConditionedServiceLevel.ByClass = []sessionpressure.WorkPressureConditionedClass{}
	return stats
}

func compactPressureWorkCalibration(calibration sessionpressure.WorkCalibrationReport) sessionpressure.WorkCalibrationReport {
	calibration.ByClass = []sessionpressure.WorkClassStats{}
	calibration.Outcomes = []sessionpressure.WorkCalibrationOutcome{}
	calibration.InterruptProjection = nil
	return calibration
}

func runPressureWorkHelper(args []string) int {
	return runPressureWorkHelperMode("work-run", args)
}

func runPressureWorkHelperMode(mode string, args []string) int {
	helper, err := resolvePressureWorkHelper()
	if err != nil {
		return sessionPressureError(err.Error(), 1)
	}
	argv := append([]string{helper, mode}, args...)
	if err := execPressureWorkHelper(helper, argv, os.Environ()); err != nil {
		return sessionPressureError("start lightweight work helper: "+err.Error(), 1)
	}
	return 0
}

// The adapter keeps the runner independently testable without retaining a
// full-size ndev process in the production wait path.
func runPressureWorkCommand(coordinator *sessionpressure.WorkCoordinator, options pressureWorkRunOptions) int {
	code, err := sessionpressure.RunWorkCommandWithExpressReuse(coordinator, sessionpressure.WorkRunOptions{
		Workload: options.workload, Cohort: options.cohort, ProfileGoTest: options.profileGoTest, Class: options.class, Wait: options.wait, Progress: options.progress, Command: options.command, NoReuse: options.noReuse, Priority: options.priority,
		Placement: options.placement, PlacementReason: options.placementReason,
	}, WorkHostAdmissionCheck, pressureWorkAdmissionRetryInterval, sessionpressure.WorkRunStreams{
		Stdin: os.Stdin, Stdout: os.Stdout, Stderr: os.Stderr, CommandFactory: pressureWorkCommandFactory,
	})
	if err != nil {
		return sessionPressureError(err.Error(), code)
	}
	return code
}

func pressureAdmissionReason(admission sessionpressure.Admission) string {
	return sessionpressure.AdmissionReason(admission)
}

func pressureWorkEnvironment(base []string, limits sessionpressure.WorkLimits, class sessionpressure.WorkClass) ([]string, error) {
	return sessionpressure.WorkEnvironment(base, limits, class)
}

func pressureWorkHeadroomText(headroom sessionpressure.MemoryHeadroom) string {
	var b strings.Builder
	if !headroom.SampleFresh {
		b.WriteString("Memory headroom: no fresh resident sample (shadow decisions refuse with no_sample).\n")
	}
	fmt.Fprintf(&b, "Memory headroom: %d MB (available %d - reserve %d - in-flight %d), level %s\n",
		headroom.HeadroomMB, headroom.AvailableMB, headroom.ReserveMB, headroom.InflightMB, headroom.Level)
	fmt.Fprintf(&b, "Leases: %d (%d ramping, charged %d MB predicted), leased RSS %d MB (known %v). Swap %d MB, swap-out %.1f MB/s, thrash latched %v\n",
		headroom.LeaseCount, headroom.RampingLeaseCount, headroom.LeasePredictedMB, headroom.LeasedRSSMB, headroom.LeasedRSSKnown,
		headroom.SwapUsedMB, headroom.SwapOutMBPerSecond, headroom.SwapThrashLatched)
	fmt.Fprintf(&b, "Peak RSS history (%dh, completed work, largest process per command):\n", headroom.PeakRSSWindowHours)
	for _, row := range headroom.PeakRSS {
		if row.Scope == "placement_key" {
			continue
		}
		fmt.Fprintf(&b, "  %-9s %-24s n=%-5d p50 %5d MB  p90 %5d MB\n", row.Scope, row.Name, row.Samples, row.P50MB, row.P90MB)
	}
	b.WriteString("Shadow only: live admission still uses capacity units. JSON includes per-check rows.\n")
	return b.String()
}

func pressureWorkPlacementText(report sessionpressure.PlacementReport) string {
	var b strings.Builder
	fmt.Fprintf(&b, "remote: enabled=%t placer=%t node=%t host=%s\n", report.Remote.Enabled, report.Remote.Placer, report.Remote.Node, report.Remote.Host)
	window := time.Duration(report.WindowSeconds) * time.Second
	fmt.Fprintf(&b, "placer (%s): %d decisions, %d local, %d remote\n", window, report.Decisions.Total, report.Decisions.Local, report.Decisions.Remote)
	for reason, count := range report.Decisions.ByReason {
		fmt.Fprintf(&b, "  %-40s %d\n", reason, count)
	}
	fmt.Fprintf(&b, "remote runs: %d, %d failed, p50 %s, p90 %s\n", report.RemoteRuns.Total, report.RemoteRuns.Failed,
		time.Duration(report.RemoteRuns.P50MS)*time.Millisecond, time.Duration(report.RemoteRuns.P90MS)*time.Millisecond)
	for reason, count := range report.LocalFallbacks {
		fmt.Fprintf(&b, "  local placement %-32s %d\n", reason, count)
	}
	if stall := report.ActiveStall; stall != nil {
		fmt.Fprintf(&b, "STALL: %s (%s, weight %d) idle for %s with %d/%d used\n", stall.OperationID, stall.Class, stall.Weight,
			time.Duration(stall.DurationMS)*time.Millisecond, stall.Used, stall.EffectiveCapacity)
	} else if stall := report.LastStall; stall != nil {
		fmt.Fprintf(&b, "last stall: %s at %s (%s)\n", stall.OperationID, stall.Since.Local().Format("15:04:05"), time.Duration(stall.DurationMS)*time.Millisecond)
	}
	for _, waiter := range report.Waiters {
		eta := "unknown"
		if waiter.ETAMS >= 0 {
			eta = (time.Duration(waiter.ETAMS) * time.Millisecond).Round(time.Second).String()
		}
		fmt.Fprintf(&b, "waiter #%d %s %s eta %s (%s)\n", waiter.Position, waiter.OperationID, waiter.Class, eta, waiter.Basis)
	}
	for _, runner := range report.Runners {
		fmt.Fprintf(&b, "runner %s: heavy %d/%d light %d/%d healthy=%t %s\n", runner.Name, runner.HeavyJobs, runner.HeavySlots, runner.LightJobs, runner.LightSlots, runner.Healthy, runner.Error)
	}
	if report.RunnersError != "" {
		fmt.Fprintf(&b, "runners: %s\n", report.RunnersError)
	}
	return b.String()
}
