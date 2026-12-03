package sessionpressure

import (
	"bufio"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/nstranquist/session-pressure/internal/filelock"
	"github.com/nstranquist/session-pressure/internal/jsonl"
)

const (
	WorkEventSchemaVersion        = 5
	minimumWorkEventSchemaVersion = 1
)

type WorkEventType string

const (
	WorkEventQueued            WorkEventType = "queued"
	WorkEventAcquired          WorkEventType = "acquired"
	WorkEventReserved          WorkEventType = "reserved"
	WorkEventReacquired        WorkEventType = "reacquired"
	WorkEventStarted           WorkEventType = "started"
	WorkEventCompleted         WorkEventType = "completed"
	WorkEventFailed            WorkEventType = "failed"
	WorkEventCancelled         WorkEventType = "cancelled"
	WorkEventExpired           WorkEventType = "expired"
	WorkEventReused            WorkEventType = "reused"
	WorkEventOverrideRequested WorkEventType = "override_requested"
)

func ParseWorkEventType(value string) (WorkEventType, error) {
	eventType := WorkEventType(strings.ToLower(strings.TrimSpace(value)))
	switch eventType {
	case WorkEventQueued, WorkEventOverrideRequested, WorkEventAcquired, WorkEventReserved, WorkEventReacquired, WorkEventStarted, WorkEventCompleted, WorkEventFailed, WorkEventCancelled, WorkEventExpired, WorkEventReused:
		return eventType, nil
	default:
		return "", fmt.Errorf("unknown work event %q; want queued, override_requested, acquired, reserved, reacquired, started, completed, failed, cancelled, expired, or reused", value)
	}
}

type WorkBlocker string

const (
	WorkBlockerNone        WorkBlocker = "none"
	WorkBlockerPressure    WorkBlocker = "pressure"
	WorkBlockerCapacity    WorkBlocker = "capacity"
	WorkBlockerFairness    WorkBlocker = "fairness"
	WorkBlockerReservation WorkBlocker = "reservation"
	WorkBlockerUpgrade     WorkBlocker = "upgrade"
	WorkBlockerStateLock   WorkBlocker = "state_lock"
	// WorkBlockerResource: the selected start did not fit measured memory
	// headroom when it would take its lease (resource admission).
	WorkBlockerResource WorkBlocker = "resource"
	// Browser admission (browser_admission.go) blocks before the work queue.
	WorkBlockerBrowserPaused WorkBlocker = "browser_paused"
	WorkBlockerBrowserMemory WorkBlocker = "browser_memory"
)

type ExpressReuseDecision string

const (
	ExpressReuseDecisionReused ExpressReuseDecision = "reused"
	ExpressReuseDecisionRan    ExpressReuseDecision = "ran"
)

type ExpressReuseRefusalReason string

const (
	ExpressReuseStaleArtifact      ExpressReuseRefusalReason = "stale_artifact"
	ExpressReuseMissingArtifact    ExpressReuseRefusalReason = "missing_artifact"
	ExpressReuseSourceChanged      ExpressReuseRefusalReason = "source_changed"
	ExpressReuseTTLExpired         ExpressReuseRefusalReason = "ttl_expired"
	ExpressReuseDisabled           ExpressReuseRefusalReason = "disabled"
	ExpressReuseReceiptUnavailable ExpressReuseRefusalReason = "receipt_unavailable"
	ExpressReuseSingleflightOnly   ExpressReuseRefusalReason = "singleflight_only"
	// ExpressReuseUndeclaredBinary marks a `go build` of a main package with no
	// -o: Go writes a binary into the working directory under a name this guard
	// does not model, so there is no artifact to verify and replaying success
	// could mask a stale or missing binary. Distinct from receipt_unavailable so
	// telemetry can size this population instead of lumping it with I/O failures.
	ExpressReuseUndeclaredBinary ExpressReuseRefusalReason = "undeclared_binary"
)

// WorkEvent is the privacy-bounded audit row for one heavy-work lifecycle.
// CommandDigest covers only the resolved executable identity and argument
// count; arguments, environment, cwd, and prompts are never serialized.
// ToolFamily is a closed-vocabulary toolchain name (work_toolfamily.go), never
// arguments; it lets placement telemetry tell Go from Node or Swift.
// PlacementKey is an opaque sha256 of the working directory and argv
// (work_placer.go). The placer matches it against remote_work_finished rows to
// learn local and remote durations for the same check; it is never reversed.
type WorkEvent struct {
	HostID         string        `json:"host_id,omitempty"`
	HostOS         string        `json:"host_os,omitempty"`
	HostArch       string        `json:"host_arch,omitempty"`
	LogicalCPUs    int           `json:"logical_cpus,omitempty"`
	SourceRevision string        `json:"source_revision,omitempty"`
	Workload       string        `json:"workload,omitempty"`
	Cohort         string        `json:"cohort,omitempty"`
	SchemaVersion  int           `json:"schema_version"`
	EventID        string        `json:"event_id"`
	RequestID      string        `json:"request_id,omitempty"`
	Timestamp      time.Time     `json:"timestamp"`
	Event          WorkEventType `json:"event"`
	OperationID    string        `json:"operation_id"`
	LeaseID        string        `json:"lease_id,omitempty"`
	Class          WorkClass     `json:"class"`
	RequestedClass WorkClass     `json:"requested_class,omitempty"`
	Weight         int           `json:"weight"`
	PID            int           `json:"pid,omitempty"`
	SessionDigest  string        `json:"session_digest,omitempty"`
	CommandDigest  string        `json:"command_digest,omitempty"`
	ToolFamily     string        `json:"tool_family,omitempty"`
	PlacementKey   string        `json:"placement_key,omitempty"`
	// PlacementFamilyKey is the coarse fallback digest (work_placement_family.go).
	PlacementFamilyKey                  string                    `json:"placement_family_key,omitempty"`
	Blocker                             WorkBlocker               `json:"blocker,omitempty"`
	QueuePosition                       int                       `json:"queue_position,omitempty"`
	QueueDepth                          int                       `json:"queue_depth,omitempty"`
	Capacity                            int                       `json:"capacity,omitempty"`
	Used                                int                       `json:"used,omitempty"`
	Available                           int                       `json:"available,omitempty"`
	WaitMilliseconds                    int64                     `json:"wait_ms,omitempty"`
	AdmissionWaitMilliseconds           int64                     `json:"admission_wait_ms,omitempty"`
	QueueWaitMilliseconds               int64                     `json:"queue_wait_ms,omitempty"`
	PressureWaitMilliseconds            int64                     `json:"pressure_wait_ms,omitempty"`
	PrestartMilliseconds                int64                     `json:"prestart_ms,omitempty"`
	RuntimeMillis                       int64                     `json:"runtime_ms,omitempty"`
	PressureLevel                       Level                     `json:"pressure_level,omitempty"`
	PressureDimension                   string                    `json:"pressure_dimension,omitempty"`
	PressureReason                      string                    `json:"pressure_reason,omitempty"`
	CoordinatedWorkAttributionAvailable bool                      `json:"coordinated_work_attribution_available,omitempty"`
	CoordinatedWorkCPUAvailable         bool                      `json:"coordinated_work_cpu_available,omitempty"`
	CoordinatedWorkCPUPercent           float64                   `json:"coordinated_work_cpu_percent,omitempty"`
	CoordinatedWorkLeaseCount           int                       `json:"coordinated_work_lease_count,omitempty"`
	CoordinatedWorkProcessCount         int                       `json:"coordinated_work_process_count,omitempty"`
	CoordinatedWorkInventoryAgeSeconds  float64                   `json:"coordinated_work_inventory_age_seconds,omitempty"`
	ExitCode                            *int                      `json:"exit_code,omitempty"`
	Outcome                             string                    `json:"outcome,omitempty"`
	SchedulingPolicy                    string                    `json:"scheduling_policy,omitempty"`
	SelectorSchemaVersion               int                       `json:"selector_schema_version,omitempty"`
	SelectedOperationID                 string                    `json:"selected_operation_id,omitempty"`
	ProtectedOperationID                string                    `json:"protected_operation_id,omitempty"`
	DecisionReason                      string                    `json:"decision_reason,omitempty"`
	BypassedCount                       int                       `json:"bypassed_count,omitempty"`
	CandidateSchedulingPolicy           string                    `json:"candidate_scheduling_policy,omitempty"`
	ShadowSelectedOperationID           string                    `json:"shadow_selected_operation_id,omitempty"`
	ShadowProtectedOperationID          string                    `json:"shadow_protected_operation_id,omitempty"`
	ShadowDecisionReason                string                    `json:"shadow_decision_reason,omitempty"`
	BatchStepCount                      int                       `json:"batch_step_count,omitempty"`
	BatchCompletedSteps                 int                       `json:"batch_completed_steps,omitempty"`
	ReuseStatus                         string                    `json:"reuse_status,omitempty"`
	ReuseDecision                       ExpressReuseDecision      `json:"reuse_decision,omitempty"`
	ReuseRefusalReason                  ExpressReuseRefusalReason `json:"reuse_refusal_reason,omitempty"`
	ReuseKeyDigest                      string                    `json:"reuse_key_digest,omitempty"`
	ReceiptDigest                       string                    `json:"receipt_digest,omitempty"`
	SingleflightWaitMS                  int64                     `json:"singleflight_wait_ms,omitempty"`
	// AdmissionDecision records why the pressure gate admitted or deferred this
	// operation. It keeps fast-lane and warning-derating populations measurable
	// and revocable from telemetry alone.
	AdmissionDecision string `json:"admission_decision,omitempty"`
	// Interactive marks an operation from an attended agent chat. Such work is
	// pinned ahead of background work and may use the capped red lane.
	Interactive bool `json:"interactive,omitempty"`
	// Terminal events record how long an idle leased group held no weight.
	IdleParkedMilliseconds int64 `json:"idle_parked_ms,omitempty"`
	IdleParkCount          int   `json:"idle_park_count,omitempty"`

	// Queue CPU evidence is measured once, at the first queue block (capacity,
	// fairness, or reservation). It separates a justified wait (a busy host)
	// from a wait behind weight that leased work reserves but does not use.
	QueueHostCPUAvailable        bool    `json:"queue_host_cpu_available,omitempty"`
	QueueHostCPUPercent          float64 `json:"queue_host_cpu_percent,omitempty"`
	QueueCoordinatedCPUAvailable bool    `json:"queue_coordinated_cpu_available,omitempty"`
	QueueCoordinatedCPUPercent   float64 `json:"queue_coordinated_cpu_percent,omitempty"`
	// QueueCoordinatedInventoryAgeSeconds is the age of the process inventory
	// behind QueueCoordinatedCPUPercent. The resident refreshes it once per
	// sample interval, so the figure can describe leased work minutes before
	// the block. Read the percent together with this age.
	QueueCoordinatedInventoryAgeSeconds float64 `json:"queue_coordinated_inventory_age_seconds,omitempty"`

	// Command* is the leased command's own resource use from wait4: user plus
	// system CPU of the command and every descendant it waited for, and the
	// largest RSS among them. Descendants still running after the command
	// exits are not included. LeaseReservedCores is the host share that the
	// lease's weight reserves at nominal capacity (weight / capacity x logical
	// CPUs). Command CPU over runtime, against it, says whether the weight fits.
	CommandCPUAvailable    bool    `json:"command_cpu_available,omitempty"`
	CommandCPUMilliseconds int64   `json:"command_cpu_ms,omitempty"`
	CommandPeakRSSMB       float64 `json:"command_peak_rss_mb,omitempty"`
	// CommandTreePeakRSSMB is the largest sampled sum over the command's
	// process tree (tree_rss.go); CommandTreePeakSamples is how many 1 s
	// samples saw the tree. Zero samples means the command ended first.
	CommandTreePeakRSSMB   float64 `json:"command_tree_peak_rss_mb,omitempty"`
	CommandTreePeakSamples int     `json:"command_tree_peak_samples,omitempty"`
	LeaseReservedCores     float64 `json:"lease_reserved_cores,omitempty"`

	// Shadow* is what memory-headroom admission (work_headroom.go) would have
	// decided at this point, recorded on queued and acquired events. It never
	// admits or refuses work. ShadowHeadroomMB may be negative.
	ShadowMemoryDecision   string `json:"shadow_memory_decision,omitempty"`
	ShadowMemoryRule       string `json:"shadow_memory_rule,omitempty"`
	ShadowPredictedPeakMB  int64  `json:"shadow_predicted_peak_mb,omitempty"`
	ShadowPredictionSource string `json:"shadow_prediction_source,omitempty"`
	ShadowHeadroomMB       int64  `json:"shadow_headroom_mb,omitempty"`

	// ShadowResource* is what resource-headroom admission
	// (work_resource_headroom.go) would have decided, as "step:dimension:reason".
	// It never admits, throttles or refuses work.
	ShadowResourceDecision string  `json:"shadow_resource_decision,omitempty"`
	ShadowResourceRule     string  `json:"shadow_resource_rule,omitempty"`
	ShadowPredictedCores   float64 `json:"shadow_predicted_cores,omitempty"`
	ShadowHeadroomCores    float64 `json:"shadow_headroom_cores,omitempty"`
	ShadowThrottleCores    int     `json:"shadow_throttle_cores,omitempty"`
	// ThrottleCores is the parallelism limit the caller applied to this
	// operation (work_throttle.go). Throttled runs stay out of the busy-core
	// history, so the cost model never learns a throttled figure as normal.
	ThrottleCores int `json:"throttle_cores,omitempty"`
	// ThrottleBackgroundIO says the run's disk I/O ran at background
	// priority (taskpolicy -d throttle), from the caller's opt-in or the
	// live resource decision.
	ThrottleBackgroundIO bool `json:"throttle_background_io,omitempty"`
	// ThrottleCPUNice is the nice value the run started at when the live
	// resource decision lowered its CPU priority; 0 means the lease default.
	ThrottleCPUNice int `json:"throttle_cpu_nice,omitempty"`
	// ResourceDecision is the live resource-admission decision
	// (WorkLimits.Admission = resource), as "step:dimension:reason" with
	// ResourceRule naming the rule. Empty when the weighted cap decided.
	ResourceDecision string `json:"resource_decision,omitempty"`
	ResourceRule     string `json:"resource_rule,omitempty"`
	// TmpdirPlacement says where a test lease's TMPDIR pointed, on started
	// events (test_tmpdir.go); TmpdirReason is its closed reason.
	TmpdirPlacement string `json:"tmpdir_placement,omitempty"`
	TmpdirReason    string `json:"tmpdir_reason,omitempty"`
}

func (event WorkEvent) Validate() error {
	if event.SchemaVersion < minimumWorkEventSchemaVersion || event.SchemaVersion > WorkEventSchemaVersion {
		return fmt.Errorf("unsupported work event schema_version %d", event.SchemaVersion)
	}
	if event.Timestamp.IsZero() {
		return errors.New("work event timestamp is required")
	}
	if !validPrivateID(event.EventID) {
		return errors.New("work event_id must be a 32-character lowercase hex identity")
	}
	if !validPrivateID(event.OperationID) {
		return errors.New("work operation_id must be a 32-character lowercase hex identity")
	}
	if event.LeaseID != "" && !validPrivateID(event.LeaseID) {
		return errors.New("work lease_id must be a 32-character lowercase hex identity")
	}
	if event.SessionDigest != "" && !validSHA256Digest(event.SessionDigest) {
		return errors.New("work session_digest must be an opaque sha256 digest")
	}
	if !validShadowResourceDecision(event.ResourceDecision) {
		return fmt.Errorf("work event resource_decision %q is not in the closed vocabulary", event.ResourceDecision)
	}
	if !validShadowResourceDecision(event.ShadowResourceDecision) {
		return fmt.Errorf("work event shadow_resource_decision %q is not in the closed vocabulary", event.ShadowResourceDecision)
	}
	if event.ShadowResourceRule != "" && !slices.Contains(resourceRuleVersions, event.ShadowResourceRule) {
		return fmt.Errorf("work event shadow_resource_rule %q is not a known rule version", event.ShadowResourceRule)
	}
	if event.ShadowThrottleCores < 0 || event.ThrottleCores < 0 {
		return errors.New("work event throttle cores must not be negative")
	}
	if event.ThrottleCPUNice < 0 || event.ThrottleCPUNice > 20 {
		return errors.New("work event throttle cpu nice must be 0 to 20")
	}
	if !validShadowMemoryDecision(event.ShadowMemoryDecision) {
		return fmt.Errorf("work event shadow_memory_decision %q is not in the closed vocabulary", event.ShadowMemoryDecision)
	}
	if event.ShadowMemoryRule != "" && event.ShadowMemoryRule != HeadroomRuleVersion && event.ShadowMemoryRule != headroomRuleVersionV2 && event.ShadowMemoryRule != headroomRuleVersionV3 && event.ShadowMemoryRule != headroomRuleVersionV4 && event.ShadowMemoryRule != headroomRuleVersionV1 {
		return fmt.Errorf("work event shadow_memory_rule %q is not a known rule version", event.ShadowMemoryRule)
	}
	switch event.ShadowPredictionSource {
	case "", predictionByKey, predictionByLoad, predictionByClass, predictionFallback:
	default:
		return fmt.Errorf("work event shadow_prediction_source %q is not in the closed vocabulary", event.ShadowPredictionSource)
	}
	if event.ShadowPredictedPeakMB < 0 {
		return errors.New("work event shadow_predicted_peak_mb must not be negative")
	}
	if event.PlacementKey != "" && !validSHA256Digest(event.PlacementKey) {
		return errors.New("work placement_key must be an opaque sha256 digest")
	}
	if event.PlacementFamilyKey != "" && !validSHA256Digest(event.PlacementFamilyKey) {
		return errors.New("work placement_family_key must be an opaque sha256 digest")
	}
	if event.ToolFamily != "" && !ValidToolFamily(event.ToolFamily) {
		return fmt.Errorf("work event tool_family %q is not in the closed vocabulary", event.ToolFamily)
	}
	if event.CommandDigest != "" && !validSHA256Digest(event.CommandDigest) {
		return errors.New("work command_digest must be an opaque sha256 digest")
	}
	if event.ReceiptDigest != "" && !validSHA256Digest(event.ReceiptDigest) {
		return errors.New("work receipt_digest must be an opaque sha256 digest")
	}
	if event.ReuseKeyDigest != "" && !validSHA256Digest(event.ReuseKeyDigest) {
		return errors.New("work reuse_key_digest must be an opaque sha256 digest")
	}
	if event.ReuseDecision != "" && event.ReuseDecision != ExpressReuseDecisionReused && event.ReuseDecision != ExpressReuseDecisionRan {
		return errors.New("work reuse_decision must be reused or ran")
	}
	switch event.ReuseRefusalReason {
	case "", ExpressReuseStaleArtifact, ExpressReuseMissingArtifact, ExpressReuseSourceChanged, ExpressReuseTTLExpired, ExpressReuseDisabled, ExpressReuseReceiptUnavailable, ExpressReuseSingleflightOnly, ExpressReuseUndeclaredBinary:
	default:
		return errors.New("work reuse_refusal_reason is invalid")
	}
	if event.ReuseRefusalReason != "" && event.ReuseDecision != ExpressReuseDecisionRan {
		return errors.New("work reuse refusal requires reuse_decision ran")
	}
	if _, err := ParseWorkClass(string(event.Class)); err != nil {
		return err
	}
	if event.RequestedClass != "" {
		if _, err := ParseWorkClass(string(event.RequestedClass)); err != nil {
			return fmt.Errorf("work requested_class: %w", err)
		}
		if event.RequestedClass == event.Class {
			return errors.New("work requested_class must be omitted when it matches class")
		}
	}
	if event.HostID != "" && !validPrivateID(event.HostID) {
		return errors.New("work host_id must be an opaque private identity")
	}
	if event.LogicalCPUs < 0 || (event.HostOS != "" && event.HostOS != "darwin" && event.HostOS != "linux") || (event.HostArch != "" && event.HostArch != "arm64" && event.HostArch != "amd64") {
		return errors.New("invalid work host cohort")
	}
	if event.RequestID != "" && !validPrivateID(event.RequestID) {
		return errors.New("work event request_id must be a 32-character lowercase hex identity")
	}
	if event.Weight < 1 || event.WaitMilliseconds < 0 || event.AdmissionWaitMilliseconds < 0 || event.QueueWaitMilliseconds < 0 || event.PressureWaitMilliseconds < 0 || event.PrestartMilliseconds < 0 || event.RuntimeMillis < 0 || event.QueuePosition < 0 || event.QueueDepth < 0 || event.Capacity < 0 || event.Used < 0 || event.Available < 0 || event.BypassedCount < 0 || event.BatchStepCount < 0 || event.BatchCompletedSteps < 0 || event.BatchCompletedSteps > event.BatchStepCount || event.SingleflightWaitMS < 0 || event.CoordinatedWorkLeaseCount < 0 || event.CoordinatedWorkProcessCount < 0 {
		return errors.New("work event weight must be positive and counters or durations cannot be negative")
	}
	if math.IsNaN(event.CoordinatedWorkCPUPercent) || math.IsInf(event.CoordinatedWorkCPUPercent, 0) || event.CoordinatedWorkCPUPercent < 0 || event.CoordinatedWorkCPUPercent > 100 {
		return errors.New("work event coordinated CPU percent must be between 0 and 100")
	}
	for _, percent := range []float64{event.QueueHostCPUPercent, event.QueueCoordinatedCPUPercent} {
		if math.IsNaN(percent) || math.IsInf(percent, 0) || percent < 0 || percent > 100 {
			return errors.New("work event queue CPU percent must be between 0 and 100")
		}
	}
	if (event.QueueHostCPUPercent > 0 && !event.QueueHostCPUAvailable) || (event.QueueCoordinatedCPUPercent > 0 && !event.QueueCoordinatedCPUAvailable) {
		return errors.New("work event queue CPU percent requires available evidence")
	}
	if event.CommandTreePeakSamples < 0 {
		return errors.New("work event command_tree_peak_samples must not be negative")
	}
	for _, value := range []float64{event.QueueCoordinatedInventoryAgeSeconds, event.CommandPeakRSSMB, event.CommandTreePeakRSSMB, event.LeaseReservedCores} {
		if math.IsNaN(value) || math.IsInf(value, 0) || value < 0 {
			return errors.New("work event resource evidence must be finite and non-negative")
		}
	}
	if event.CommandCPUMilliseconds < 0 || (event.CommandCPUMilliseconds > 0 && !event.CommandCPUAvailable) {
		return errors.New("work event command CPU must be non-negative and requires available evidence")
	}
	if math.IsNaN(event.CoordinatedWorkInventoryAgeSeconds) || math.IsInf(event.CoordinatedWorkInventoryAgeSeconds, 0) || event.CoordinatedWorkInventoryAgeSeconds < 0 {
		return errors.New("work event coordinated inventory age cannot be negative or non-finite")
	}
	if event.CoordinatedWorkCPUAvailable && !event.CoordinatedWorkAttributionAvailable {
		return errors.New("work event coordinated CPU requires available attribution")
	}
	if _, err := ParseWorkEventType(string(event.Event)); err != nil {
		return err
	}
	if event.Blocker != "" {
		switch event.Blocker {
		case WorkBlockerNone, WorkBlockerPressure, WorkBlockerCapacity, WorkBlockerFairness, WorkBlockerReservation, WorkBlockerResource, WorkBlockerUpgrade, WorkBlockerStateLock, WorkBlockerBrowserPaused, WorkBlockerBrowserMemory:
		default:
			return fmt.Errorf("unknown work blocker %q", event.Blocker)
		}
	}
	switch event.PressureDimension {
	case "", "cpu", "io", "memory", "storage", "swap", "thermal", "unknown":
	default:
		return fmt.Errorf("unknown work pressure_dimension %q", event.PressureDimension)
	}
	if !validTestTmpdirPlacement(event.TmpdirPlacement, event.TmpdirReason) {
		return fmt.Errorf("work event tmpdir placement %q with reason %q is not in the closed vocabulary", event.TmpdirPlacement, event.TmpdirReason)
	}
	if (event.Event == WorkEventAcquired || event.Event == WorkEventReserved || event.Event == WorkEventReacquired || event.Event == WorkEventStarted || event.Event == WorkEventCompleted) && event.LeaseID == "" {
		return fmt.Errorf("work %s event requires lease_id", event.Event)
	}
	if event.Event == WorkEventQueued && event.LeaseID != "" {
		return errors.New("work queued event cannot contain lease_id")
	}
	return nil
}

func validPrivateID(value string) bool {
	decoded, err := hex.DecodeString(value)
	return err == nil && len(decoded) == 16 && value == strings.ToLower(value)
}

func validSHA256Digest(value string) bool {
	if !strings.HasPrefix(value, "sha256:") {
		return false
	}
	decoded, err := hex.DecodeString(strings.TrimPrefix(value, "sha256:"))
	return err == nil && len(decoded) == sha256.Size && value == strings.ToLower(value)
}

func NewWorkOperationID() (string, error) { return randomPrivateID() }

func randomPrivateID() (string, error) {
	var random [16]byte
	if _, err := rand.Read(random[:]); err != nil {
		return "", fmt.Errorf("generate work identity: %w", err)
	}
	return hex.EncodeToString(random[:]), nil
}

func workEventID(operationID string, eventType WorkEventType, leaseID string) string {
	digest := sha256.Sum256([]byte(operationID + "\x00" + string(eventType) + "\x00" + leaseID))
	return hex.EncodeToString(digest[:16])
}

func workEventIdentity(event WorkEvent) string {
	if event.Event == WorkEventOverrideRequested {
		// New override events carry a cryptographic request identity so two
		// distinct requests remain auditable even when the wall clock has the
		// same value. Timestamp fallback preserves identity for schema-3 rows
		// written before request_id was introduced.
		identity := event.RequestID
		if identity == "" {
			identity = event.Timestamp.UTC().Format(time.RFC3339Nano)
		}
		digest := sha256.Sum256([]byte(event.OperationID + "\x00" + string(event.Event) + "\x00" + identity))
		return hex.EncodeToString(digest[:16])
	}
	return workEventID(event.OperationID, event.Event, event.LeaseID)
}

func CommandShapeDigest(resolvedExecutable string, argumentCount int) string {
	shape := strings.TrimSpace(resolvedExecutable) + "\x00argc=" + fmt.Sprint(max(0, argumentCount))
	digest := sha256.Sum256([]byte(shape))
	return "sha256:" + hex.EncodeToString(digest[:])
}

func DetectedAgentSessionDigest(environment []string) string {
	for _, key := range []string{"CODEX_THREAD_ID", "CLAUDE_SESSION_ID", "GROK_SESSION_ID", "KIMI_SESSION_ID"} {
		prefix := key + "="
		for _, value := range environment {
			if strings.HasPrefix(value, prefix) {
				raw := strings.TrimSpace(strings.TrimPrefix(value, prefix))
				if raw == "" {
					continue
				}
				digest := sha256.Sum256([]byte(key + "\x00" + raw))
				return "sha256:" + hex.EncodeToString(digest[:])
			}
		}
	}
	return ""
}

type WorkEventFilter struct {
	Since time.Time
	Limit int
	Class WorkClass
	Event WorkEventType
	// OperationID narrows the ledger to one operation's lifecycle. Without it a
	// single-operation inspector has to read the whole window and discard nearly
	// all of it.
	OperationID string
}

type WorkEventStore struct {
	Dir string
	Now func() time.Time
	// scanOnly bypasses the SQLite read index (benchmarks and parity tests).
	scanOnly bool
	// appendWindowHook runs while an append holds the shard's event identity
	// lock, after the duplicate check and before the write. Tests use it to
	// prove that the lock serializes this window.
	appendWindowHook func()
}

// Lock deadlines of a work event append. They are variables so that a test
// that queues many appends on one lock can wait for the queue instead of
// measuring the host's load.
var (
	workEventIdentityLockTimeout = 5 * time.Second
	workHostIdentityLockTimeout  = time.Second
)

func NewWorkEventStore(dir string) *WorkEventStore {
	return &WorkEventStore{Dir: dir, Now: time.Now}
}

func (store *WorkEventStore) dayPath(at time.Time) string {
	return filepath.Join(store.Dir, "work-events-"+at.Local().Format("20060102")+".jsonl")
}

func (store *WorkEventStore) AppendDurable(event WorkEvent) error {
	if store == nil || strings.TrimSpace(store.Dir) == "" {
		return errors.New("work event store directory is required")
	}
	if event.SchemaVersion == 0 {
		event.SchemaVersion = WorkEventSchemaVersion
	}
	now := time.Now
	if store.Now != nil {
		now = store.Now
	}
	current := now().UTC()
	if event.Timestamp.IsZero() {
		event.Timestamp = current
	}
	if event.Timestamp.After(current.Add(maximumWorkClockSkew)) {
		return fmt.Errorf("work event timestamp %s is beyond allowed clock skew", event.Timestamp.Format(time.RFC3339Nano))
	}
	event.EventID = workEventIdentity(event)
	event.SessionDigest = boundedText(event.SessionDigest, 80)
	event.CommandDigest = boundedText(event.CommandDigest, 80)
	event.PressureDimension = boundedText(event.PressureDimension, 32)
	event.PressureReason = boundedText(event.PressureReason, actionReasonLimit)
	event.Outcome = boundedText(event.Outcome, 64)
	if err := event.Validate(); err != nil {
		return err
	}
	if event.HostID == "" {
		hostID, err := workHostIdentity(store.Dir)
		if err != nil {
			return err
		}
		event.HostID, event.HostOS, event.HostArch, event.LogicalCPUs, event.SourceRevision = hostID, runtime.GOOS, runtime.GOARCH, runtime.NumCPU(), SourceRevision()
	}
	body, err := json.Marshal(event)
	if err != nil {
		return err
	}
	if !store.scanOnly {
		return store.appendWorkEventSQLite(event, body)
	}
	path := store.dayPath(event.Timestamp)
	ctx, cancel := context.WithTimeout(context.Background(), workEventIdentityLockTimeout)
	defer cancel()
	// jsonl.AppendLineDurable owns the shard lock. A separate identity lock
	// serializes the read-before-append idempotency check without recursively
	// acquiring the same non-reentrant file lock.
	unlock, err := filelock.AcquireContext(ctx, path+".identity", workEventIdentityLockTimeout)
	if err != nil {
		return fmt.Errorf("lock work event ledger: %w", err)
	}
	defer unlock()
	exists, indexErr := store.indexedWorkEventExists(path, event.EventID)
	if indexErr != nil {
		// The read index is an accelerator; the JSONL ledger stays authoritative.
		exists, err = workEventIDExists(path, event.EventID)
		if err != nil {
			return err
		}
	}
	if exists {
		return nil
	}
	if hook := store.appendWindowHook; hook != nil {
		hook()
	}
	if err := jsonl.AppendLineDurable(path, body, 0o600); err != nil {
		return err
	}
	if indexErr == nil {
		// Best effort: a failed import is retried by the next sync.
		_ = store.indexAppendedWorkEvent(path)
	}
	return nil
}

func workEventIDExists(path, eventID string) (exists bool, resultErr error) {
	file, err := os.Open(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		return false, err
	}
	defer func() { resultErr = errors.Join(resultErr, file.Close()) }()
	scanner := bufio.NewScanner(file)
	scanner.Buffer(make([]byte, 4096), 1<<20)
	for scanner.Scan() {
		var identity struct {
			EventID string `json:"event_id"`
		}
		if err := json.Unmarshal(scanner.Bytes(), &identity); err != nil {
			return false, fmt.Errorf("decode work event identity: %w", err)
		}
		if identity.EventID == eventID {
			return true, nil
		}
	}
	return false, scanner.Err()
}

func (store *WorkEventStore) operationHasTerminal(operationID string) (bool, error) {
	if found, err := store.indexedOperationHasTerminal(operationID); err == nil {
		return found, nil
	}
	paths, err := filepath.Glob(filepath.Join(store.Dir, "work-events-*.jsonl"))
	if err != nil {
		return false, err
	}
	for _, path := range paths {
		rows, err := readWorkEventRows(path, WorkEventFilter{})
		if err != nil {
			return false, err
		}
		for _, event := range rows {
			if event.OperationID == operationID && isWorkTerminalEvent(event.Event) {
				return true, nil
			}
		}
	}
	return false, nil
}

// Read returns the filtered event corpus, silently dropping any operation whose
// lifecycle does not validate. Callers that need to report the drop should use
// ReadWithDiagnostics instead.
func (store *WorkEventStore) Read(filter WorkEventFilter) ([]WorkEvent, error) {
	rows, _, err := store.ReadWithDiagnostics(filter)
	return rows, err
}

// ReadWithDiagnostics returns the filtered event corpus plus what it had to drop.
// Structural faults that make the whole shard untrustworthy — unreadable files,
// undecodable rows, duplicate event IDs, impossible timestamps — still fail
// closed; only per-operation lifecycle faults are tolerated.
func (store *WorkEventStore) ReadWithDiagnostics(filter WorkEventFilter) ([]WorkEvent, WorkEventDiagnostics, error) {
	rows, diagnostics, err := store.readAll(filter)
	if err != nil {
		return nil, WorkEventDiagnostics{}, err
	}
	return rows, diagnostics, nil
}

func (store *WorkEventStore) readAll(filter WorkEventFilter) ([]WorkEvent, WorkEventDiagnostics, error) {
	if store == nil || strings.TrimSpace(store.Dir) == "" {
		return nil, WorkEventDiagnostics{}, errors.New("work event store directory is required")
	}
	if filter.Event != "" {
		if _, err := ParseWorkEventType(string(filter.Event)); err != nil {
			return nil, WorkEventDiagnostics{}, err
		}
	}
	if filter.Class != "" {
		if _, err := ParseWorkClass(string(filter.Class)); err != nil {
			return nil, WorkEventDiagnostics{}, err
		}
	}
	if filter.OperationID != "" && !validPrivateID(filter.OperationID) {
		return nil, WorkEventDiagnostics{}, errors.New("work event operation_id must be a 32-character lowercase hex identity")
	}
	now := time.Now
	if store.Now != nil {
		now = store.Now
	}
	maximumTimestamp := now().UTC().Add(maximumWorkClockSkew)
	rows, indexErr := store.indexedWorkEventRows(filter, maximumTimestamp)
	if indexErr != nil && isWorkEventLedgerFault(indexErr) {
		return nil, WorkEventDiagnostics{}, indexErr
	}
	if indexErr != nil {
		var err error
		rows, err = store.scanWorkEventRows(maximumTimestamp)
		if err != nil {
			return nil, WorkEventDiagnostics{}, err
		}
		rows = scopeWorkEventRows(rows, filter)
	}
	return finishWorkEventRead(rows, filter)
}

// Match the index's whole-operation selection before lifecycle validation.
// An unavailable index must not add unrelated lifecycle warnings to an
// otherwise identical filtered read. Structural ledger faults are still
// checked globally by scanWorkEventRows before this selection.
func scopeWorkEventRows(rows []WorkEvent, filter WorkEventFilter) []WorkEvent {
	if filter.Since.IsZero() && filter.Class == "" && filter.Event == "" && filter.OperationID == "" {
		return rows
	}
	matching := make(map[string]struct{})
	for _, event := range rows {
		if (!filter.Since.IsZero() && event.Timestamp.Before(filter.Since)) ||
			(filter.Class != "" && event.Class != filter.Class) ||
			(filter.Event != "" && event.Event != filter.Event) ||
			(filter.OperationID != "" && event.OperationID != filter.OperationID) {
			continue
		}
		matching[event.OperationID] = struct{}{}
	}
	selected := rows[:0]
	for _, event := range rows {
		if _, ok := matching[event.OperationID]; ok {
			selected = append(selected, event)
		}
	}
	return selected
}

// isWorkEventLedgerFault separates a structural fault in the ledger itself
// (which the full scan would report identically) from an index problem
// (which falls back to the scan).
func isWorkEventLedgerFault(err error) bool {
	message := err.Error()
	return strings.Contains(message, "duplicate work event_id") ||
		strings.Contains(message, "beyond allowed clock skew") ||
		strings.Contains(message, "decode work event") ||
		strings.Contains(message, "validate work event")
}

// scanWorkEventRows is the index-free full scan of every shard.
func (store *WorkEventStore) scanWorkEventRows(maximumTimestamp time.Time) ([]WorkEvent, error) {
	paths, err := filepath.Glob(filepath.Join(store.Dir, "work-events-*.jsonl"))
	if err != nil {
		return nil, err
	}
	sort.Strings(paths)
	rows := make([]WorkEvent, 0)
	seen := map[string]struct{}{}
	for _, path := range paths {
		fileRows, readErr := readWorkEventRows(path, WorkEventFilter{})
		if readErr != nil {
			return nil, readErr
		}
		for _, event := range fileRows {
			if event.Timestamp.After(maximumTimestamp) {
				return nil, fmt.Errorf("work event %s timestamp %s is beyond allowed clock skew", event.EventID, event.Timestamp.Format(time.RFC3339Nano))
			}
			if _, duplicate := seen[event.EventID]; duplicate {
				return nil, fmt.Errorf("duplicate work event_id %s", event.EventID)
			}
			seen[event.EventID] = struct{}{}
			rows = append(rows, event)
		}
	}
	return rows, nil
}

// finishWorkEventRead orders rows, drops operations whose lifecycle does not
// validate, and applies the filter.
func finishWorkEventRead(rows []WorkEvent, filter WorkEventFilter) ([]WorkEvent, WorkEventDiagnostics, error) {
	sort.SliceStable(rows, func(i, j int) bool {
		if rows[i].Timestamp.Equal(rows[j].Timestamp) {
			if rows[i].OperationID == rows[j].OperationID {
				left, right := workEventOrder(rows[i].Event), workEventOrder(rows[j].Event)
				if left != right {
					return left < right
				}
			}
			return rows[i].EventID < rows[j].EventID
		}
		return rows[i].Timestamp.Before(rows[j].Timestamp)
	})
	failed, diagnostics := partitionWorkEventLifecycle(rows)
	filtered := make([]WorkEvent, 0, len(rows))
	for _, event := range rows {
		if _, bad := failed[event.OperationID]; bad {
			continue
		}
		if !filter.Since.IsZero() && event.Timestamp.Before(filter.Since) {
			continue
		}
		if filter.Class != "" && event.Class != filter.Class {
			continue
		}
		if filter.Event != "" && event.Event != filter.Event {
			continue
		}
		if filter.OperationID != "" && event.OperationID != filter.OperationID {
			continue
		}
		filtered = append(filtered, event)
	}
	if filter.Limit > 0 && len(filtered) > filter.Limit {
		filtered = filtered[len(filtered)-filter.Limit:]
	}
	return filtered, diagnostics, nil
}

// CountWrapperInterruptOperations streams only the day shards intersecting the
// requested window. The resident heartbeat needs one closed count, not the
// complete WorkEvent corpus and every calibration aggregate. Keeping this path
// streaming prevents 24-hour work history from becoming resident heap. This
// is a one-shot count; the resident keeps a wrapperInterruptCounter instead,
// which parses only the bytes appended since its previous count.
func (store *WorkEventStore) CountWrapperInterruptOperations(since, generatedAt time.Time) (int, error) {
	if store == nil || strings.TrimSpace(store.Dir) == "" {
		return 0, errors.New("work event store directory is required")
	}
	now := time.Now
	if store.Now != nil {
		now = store.Now
	}
	if generatedAt.IsZero() {
		generatedAt = now().UTC()
	}
	return newWrapperInterruptCounter(store.Dir).count(since, generatedAt)
}

// workEventLifecycle is the per-operation validation state. It is compact
// because the resident keeps one per operation for a whole day (about 5,000
// by evening): identities are 64-bit hashes, enum strings are the
// package constants, seen event types are a bit set, and the terminal event
// keeps only the fields the reconciliation rule reads.
type workEventLifecycle struct {
	class         WorkClass
	weight        int
	leaseID       uint64
	commandDigest uint64
	sessionDigest uint64
	lastOrder     int8
	reserved      bool
	seen          uint16
	otherSeen     map[WorkEventType]struct{} // event types outside the closed set
	terminal      WorkEventType
	terminalEvent workTerminalRecord
}

// workTerminalRecord is the part of a terminal event that
// lateRealTerminalAfter reads. Operation, class and weight are the
// lifecycle's own.
type workTerminalRecord struct {
	event   WorkEventType
	outcome string
	leaseID uint64
	pid     int
	at      time.Time
}

func workTerminalRecordOf(event WorkEvent) workTerminalRecord {
	outcome := ""
	switch event.Outcome {
	case "dead_lease_owner":
		outcome = "dead_lease_owner"
	case "reused_lease_pid":
		outcome = "reused_lease_pid"
	}
	return workTerminalRecord{event: internWorkEventType(event.Event), outcome: outcome, leaseID: workIdentityHash(event.LeaseID), pid: event.PID, at: event.Timestamp}
}

// workIdentityHash is FNV-1a 64 of an identity; zero means empty.
func workIdentityHash(value string) uint64 {
	if value == "" {
		return 0
	}
	hash := uint64(14695981039346656037)
	for index := 0; index < len(value); index++ {
		hash ^= uint64(value[index])
		hash *= 1099511628211
	}
	if hash == 0 {
		hash = 1
	}
	return hash
}

var workEventTypeBits = map[WorkEventType]uint16{
	WorkEventQueued: 1 << 0, WorkEventAcquired: 1 << 1, WorkEventReserved: 1 << 2, WorkEventReacquired: 1 << 3,
	WorkEventStarted: 1 << 4, WorkEventCompleted: 1 << 5, WorkEventFailed: 1 << 6, WorkEventCancelled: 1 << 7,
	WorkEventExpired: 1 << 8, WorkEventReused: 1 << 9, WorkEventOverrideRequested: 1 << 10,
}

var workClassConstants = map[WorkClass]WorkClass{
	WorkClassTest: WorkClassTest, WorkClassBuild: WorkClassBuild, WorkClassExpressTest: WorkClassExpressTest,
	WorkClassExpressBuild: WorkClassExpressBuild, WorkClassInstall: WorkClassInstall, WorkClassEmulator: WorkClassEmulator,
	WorkClassBrowser: WorkClassBrowser, WorkClassHeavy: WorkClassHeavy, WorkClassBenchmark: WorkClassBenchmark,
	WorkClassBenchmarkExclusive: WorkClassBenchmarkExclusive, WorkClassReclaim: WorkClassReclaim,
}

// internWorkEventType returns the package constant so a decoded row's string
// is not retained.
func internWorkEventType(value WorkEventType) WorkEventType {
	if workEventTypeBits[value] == 0 {
		return value
	}
	for known := range workEventTypeBits {
		if known == value {
			return known
		}
	}
	return value
}

func internWorkClass(value WorkClass) WorkClass {
	if known, ok := workClassConstants[value]; ok {
		return known
	}
	return value
}

func (state *workEventLifecycle) markSeen(eventType WorkEventType) (duplicate bool) {
	if bit := workEventTypeBits[eventType]; bit != 0 {
		duplicate = state.seen&bit != 0
		state.seen |= bit
		return duplicate
	}
	if state.otherSeen == nil {
		state.otherSeen = make(map[WorkEventType]struct{})
	}
	_, duplicate = state.otherSeen[eventType]
	state.otherSeen[eventType] = struct{}{}
	return duplicate
}

type workEventLifecycleValidator struct {
	operations map[string]*workEventLifecycle
}

func newWorkEventLifecycleValidator() *workEventLifecycleValidator {
	return &workEventLifecycleValidator{operations: make(map[string]*workEventLifecycle)}
}

func (validator *workEventLifecycleValidator) add(event WorkEvent) error {
	state := validator.operations[event.OperationID]
	if state == nil {
		state = &workEventLifecycle{class: internWorkClass(event.Class), weight: event.Weight, lastOrder: -1}
		validator.operations[event.OperationID] = state
	}
	if event.Class != state.class || event.Weight != state.weight {
		return fmt.Errorf("work operation %s changed class or weight", event.OperationID)
	}
	if duplicate := state.markSeen(event.Event); duplicate && event.Event != WorkEventOverrideRequested && event.Event != WorkEventReserved && event.Event != WorkEventReacquired {
		return fmt.Errorf("work operation %s contains duplicate %s event", event.OperationID, event.Event)
	}
	// An override is an operator annotation, not a lifecycle stage. A pressure
	// reservation returns an operation to the waiter set, where OverrideWaiter
	// still finds it, so override_requested is legitimately reachable after
	// acquired and reserved. Exempt it from the monotonic order check and leave
	// the cursor untouched; workEventOrder keeps its rank because it also breaks
	// sort ties between same-timestamp events.
	if event.Event == WorkEventOverrideRequested {
		if state.terminal != "" {
			return fmt.Errorf("work operation %s recorded %s after terminal %s", event.OperationID, event.Event, state.terminal)
		}
	} else {
		order := int8(workEventOrder(event.Event))
		pressureCycle := event.Event == WorkEventReserved && state.lastOrder == int8(workEventOrder(WorkEventReacquired)) && !state.reserved
		if order < state.lastOrder && !pressureCycle {
			return fmt.Errorf("work operation %s lifecycle is out of order at %s", event.OperationID, event.Event)
		}
		state.lastOrder = order
	}
	if leaseID := workIdentityHash(event.LeaseID); leaseID != 0 {
		if state.leaseID != 0 && state.leaseID != leaseID {
			if event.Event != WorkEventReacquired || !state.reserved {
				return fmt.Errorf("work operation %s changed lease identity", event.OperationID)
			}
		}
		state.leaseID = leaseID
	}
	if event.Event == WorkEventReserved {
		if state.reserved {
			return fmt.Errorf("work operation %s reserved an already-reserved lease", event.OperationID)
		}
		state.reserved = true
	}
	if event.Event == WorkEventReacquired {
		if !state.reserved {
			return fmt.Errorf("work operation %s reacquired without a pressure reservation", event.OperationID)
		}
		state.reserved = false
	}
	if digest := workIdentityHash(event.CommandDigest); digest != 0 {
		if state.commandDigest != 0 && state.commandDigest != digest {
			return fmt.Errorf("work operation %s changed command digest", event.OperationID)
		}
		state.commandDigest = digest
	}
	if digest := workIdentityHash(event.SessionDigest); digest != 0 {
		if state.sessionDigest != 0 && state.sessionDigest != digest {
			return fmt.Errorf("work operation %s changed session digest", event.OperationID)
		}
		state.sessionDigest = digest
	}
	if isWorkTerminalEvent(event.Event) {
		if state.terminal != "" {
			if event.Event == WorkEventExpired && state.terminal != WorkEventExpired && isReconciliationExpiration(event.Outcome) {
				// Preserve and tolerate a historical cleanup receipt emitted after
				// the real child outcome. Consumers retain the first terminal event.
				return nil
			}
			if state.terminalEvent.lateRealTerminalAfter(event) {
				// A reconciler can observe the child exit in the narrow interval before
				// its wrapper persists the real outcome. Preserve both immutable rows,
				// but make the same-lease receipt the lifecycle authority.
				state.terminal = internWorkEventType(event.Event)
				state.terminalEvent = workTerminalRecordOf(event)
				return nil
			}
			return fmt.Errorf("work operation %s contains multiple terminal events %s and %s", event.OperationID, state.terminal, event.Event)
		}
		state.terminal = internWorkEventType(event.Event)
		state.terminalEvent = workTerminalRecordOf(event)
	}
	return nil
}

func validateWorkEventLifecycle(rows []WorkEvent) error {
	validator := newWorkEventLifecycleValidator()
	for _, event := range rows {
		if err := validator.add(event); err != nil {
			return err
		}
	}
	return nil
}

// WorkEventDiagnostics reports what a tolerant read had to drop. A telemetry
// reader must be more robust than its writer: one unmodelled operation must not
// blind every consumer for the whole retention window. Skips are surfaced, never
// silent, so a shrinking population is always attributable.
type WorkEventDiagnostics struct {
	SkippedOperations int      `json:"skipped_operations"`
	SkippedEvents     int      `json:"skipped_events"`
	Reasons           []string `json:"reasons,omitempty"`
}

// Degraded reports whether any operation was dropped from the read.
func (diagnostics WorkEventDiagnostics) Degraded() bool {
	return diagnostics.SkippedOperations > 0
}

// maximumWorkEventSkipReasons bounds the reason list so a systematically corrupt
// shard cannot turn a diagnostic field into an unbounded payload.
const maximumWorkEventSkipReasons = 8

// partitionWorkEventLifecycle validates every operation independently and returns
// the operation IDs that failed. Once an operation fails, its later events are
// not fed back into the validator, because its accumulated state is no longer
// trustworthy.
func partitionWorkEventLifecycle(rows []WorkEvent) (map[string]string, WorkEventDiagnostics) {
	validator := newWorkEventLifecycleValidator()
	failed := make(map[string]string)
	for _, event := range rows {
		if _, bad := failed[event.OperationID]; bad {
			continue
		}
		if err := validator.add(event); err != nil {
			failed[event.OperationID] = err.Error()
		}
	}
	if len(failed) == 0 {
		return failed, WorkEventDiagnostics{}
	}
	diagnostics := WorkEventDiagnostics{SkippedOperations: len(failed)}
	for _, event := range rows {
		if _, bad := failed[event.OperationID]; bad {
			diagnostics.SkippedEvents++
		}
	}
	reasons := make([]string, 0, len(failed))
	for _, reason := range failed {
		reasons = append(reasons, reason)
	}
	sort.Strings(reasons)
	if len(reasons) > maximumWorkEventSkipReasons {
		reasons = reasons[:maximumWorkEventSkipReasons]
	}
	diagnostics.Reasons = reasons
	return failed, diagnostics
}

func isWorkTerminalEvent(event WorkEventType) bool {
	return event == WorkEventCompleted || event == WorkEventFailed || event == WorkEventCancelled || event == WorkEventExpired || event == WorkEventReused
}

func isReconciliationExpiration(outcome string) bool {
	switch outcome {
	case "dead_lease_owner", "reused_lease_pid", "dead_waiter_owner", "reused_waiter_pid":
		return true
	default:
		return false
	}
}

const maximumLateReconciliationTerminalLag = 5 * time.Second

func isLateRealTerminalAfterReconciliation(expired, terminal WorkEvent) bool {
	if expired.OperationID != terminal.OperationID || expired.Class != terminal.Class || expired.Weight != terminal.Weight {
		return false
	}
	return workTerminalRecordOf(expired).lateRealTerminalAfter(terminal)
}

// lateRealTerminalAfter reports whether terminal is the wrapper's real outcome
// arriving after a reconciliation expiry of the same lease and pid. The
// caller has already matched operation, class and weight.
func (expired workTerminalRecord) lateRealTerminalAfter(terminal WorkEvent) bool {
	if expired.event != WorkEventExpired || expired.outcome == "" {
		return false
	}
	if terminal.Event != WorkEventCompleted && terminal.Event != WorkEventFailed && terminal.Event != WorkEventCancelled {
		return false
	}
	if terminal.ExitCode == nil || !validSHA256Digest(terminal.CommandDigest) {
		return false
	}
	if expired.leaseID == 0 || expired.leaseID != workIdentityHash(terminal.LeaseID) || expired.pid <= 0 || expired.pid != terminal.PID {
		return false
	}
	lag := terminal.Timestamp.Sub(expired.at)
	return lag >= 0 && lag <= maximumLateReconciliationTerminalLag
}

func normalizeLateReconciliationTerminals(events []WorkEvent) ([]WorkEvent, int) {
	expiredByOperation := make(map[string]WorkEvent)
	recovered := make(map[string]struct{})
	for _, event := range events {
		if event.Event == WorkEventExpired {
			expiredByOperation[event.OperationID] = event
			continue
		}
		if expired, ok := expiredByOperation[event.OperationID]; ok && isLateRealTerminalAfterReconciliation(expired, event) {
			recovered[event.OperationID] = struct{}{}
		}
	}
	if len(recovered) == 0 {
		return events, 0
	}
	normalized := make([]WorkEvent, 0, len(events)-len(recovered))
	for _, event := range events {
		if event.Event == WorkEventExpired {
			if _, ok := recovered[event.OperationID]; ok {
				continue
			}
		}
		normalized = append(normalized, event)
	}
	return normalized, len(recovered)
}

func workEventOrder(eventType WorkEventType) int {
	switch eventType {
	case WorkEventQueued:
		return 0
	case WorkEventOverrideRequested:
		return 1
	case WorkEventAcquired:
		return 2
	case WorkEventReserved:
		return 3
	case WorkEventReacquired:
		return 4
	case WorkEventStarted:
		return 5
	case WorkEventCompleted, WorkEventFailed, WorkEventCancelled, WorkEventExpired, WorkEventReused:
		return 6
	default:
		return 6
	}
}

func readWorkEventRows(path string, filter WorkEventFilter) (rows []WorkEvent, resultErr error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer func() { resultErr = errors.Join(resultErr, file.Close()) }()
	scanner := bufio.NewScanner(file)
	scanner.Buffer(make([]byte, 4096), 1<<20)
	line := 0
	for scanner.Scan() {
		line++
		var event WorkEvent
		if err := json.Unmarshal(scanner.Bytes(), &event); err != nil {
			return nil, fmt.Errorf("decode work event %s line %d: %w", filepath.Base(path), line, err)
		}
		if err := event.Validate(); err != nil {
			return nil, fmt.Errorf("validate work event %s line %d: %w", filepath.Base(path), line, err)
		}
		if !filter.Since.IsZero() && event.Timestamp.Before(filter.Since) {
			continue
		}
		if filter.Class != "" && event.Class != filter.Class {
			continue
		}
		if filter.Event != "" && event.Event != filter.Event {
			continue
		}
		if filter.OperationID != "" && event.OperationID != filter.OperationID {
			continue
		}
		rows = append(rows, event)
	}
	return rows, scanner.Err()
}

func (store *WorkEventStore) Prune(retentionDays int) error {
	if store == nil || strings.TrimSpace(store.Dir) == "" {
		return errors.New("work event store directory is required")
	}
	if retentionDays < 1 {
		return errors.New("work event retention must be positive")
	}
	now := time.Now
	if store.Now != nil {
		now = store.Now
	}
	cutoff := now().AddDate(0, 0, -retentionDays)
	cutoffDay := time.Date(cutoff.Year(), cutoff.Month(), cutoff.Day(), 0, 0, 0, 0, time.Local)
	paths, err := filepath.Glob(filepath.Join(store.Dir, "work-events-*.jsonl"))
	if err != nil {
		return err
	}
	for _, path := range paths {
		dateText := strings.TrimSuffix(strings.TrimPrefix(filepath.Base(path), "work-events-"), ".jsonl")
		day, parseErr := time.ParseInLocation("20060102", dateText, time.Local)
		if parseErr == nil && day.Before(cutoffDay) {
			// History is never deleted: archive the aged day file (verified gzip).
			if _, err := jsonl.ArchiveFile(path); err != nil && !errors.Is(err, os.ErrNotExist) {
				return err
			}
		}
	}
	// Best effort: the index is derived from live shards; archived shards keep the rows.
	_ = store.pruneWorkEventIndex()
	return nil
}

type WorkDurationStats struct {
	AverageMS int64 `json:"average_ms"`
	P95MS     int64 `json:"p95_ms"`
	MaximumMS int64 `json:"maximum_ms"`
}

type WorkRatioStats struct {
	Average float64 `json:"average"`
	P95     float64 `json:"p95"`
	Maximum float64 `json:"maximum"`
}

type WorkClassStats struct {
	Class           WorkClass         `json:"class"`
	Operations      int               `json:"operations"`
	Acquired        int               `json:"acquired"`
	Completed       int               `json:"completed"`
	Failed          int               `json:"failed"`
	Cancelled       int               `json:"cancelled"`
	Expired         int               `json:"expired"`
	Reused          int               `json:"reused"`
	Wait            WorkDurationStats `json:"wait"`
	Runtime         WorkDurationStats `json:"runtime"`
	WaitToRuntime   WorkRatioStats    `json:"wait_to_runtime"`
	BoundedSlowdown WorkRatioStats    `json:"bounded_slowdown"`
}

type WorkReviewSignals struct {
	CPUOnlyDeferrals                   int `json:"cpu_only_deferrals"`
	CPUDeferralsWithCoordinatedWork    int `json:"cpu_deferrals_with_coordinated_work"`
	CPUDeferralsWithoutCoordinatedWork int `json:"cpu_deferrals_without_coordinated_work"`
	CPUDeferralsAttributionUnavailable int `json:"cpu_deferrals_attribution_unavailable"`
	MemoryDeferrals                    int `json:"memory_deferrals"`
	StorageDeferrals                   int `json:"storage_deferrals"`
	LongWaitOperations                 int `json:"long_wait_operations"`
	IncompleteOperations               int `json:"incomplete_operations"`
	ExpiredOwnerEvents                 int `json:"expired_owner_events"`
	ReconciliationRaceRecoveries       int `json:"reconciliation_race_recoveries"`
	CancelledOperations                int `json:"cancelled_operations"`
	// WrapperInterruptOperations counts cancelled work with a closed interrupt
	// outcome/reason, including ambiguous legacy interruptions. Never argv-based.
	WrapperInterruptOperations int `json:"wrapper_interrupt_operations"`
	SignalCancelOperations     int `json:"signal_cancel_operations"`
	WaitTimeoutOperations      int `json:"wait_timeout_operations"`
	LegacyInterruptOperations  int `json:"legacy_interrupt_operations"`
	BypassedAdmissions         int `json:"bypassed_admissions"`
	ProtectedAcquisitions      int `json:"protected_acquisitions"`
	ReservationDeferrals       int `json:"reservation_deferrals"`
	CacheHits                  int `json:"cache_hits"`
	CacheMisses                int `json:"cache_misses"`
	SingleflightWaits          int `json:"singleflight_waits"`
	OperatorOverrides          int `json:"operator_overrides"`
	AgentPriorityRequests      int `json:"agent_priority_requests"`
	ClassReclassifications     int `json:"class_reclassifications"`
	FullToExpressAdjustments   int `json:"full_to_express_adjustments"`
	ExpressToFullAdjustments   int `json:"express_to_full_adjustments"`
	WarningCapacityAdmissions  int `json:"warning_capacity_admissions"`
	WarningCapacityDeferrals   int `json:"warning_capacity_deferrals"`
	SwapThrashAdmissions       int `json:"swap_thrash_admissions"`
	SwapThrashDeferrals        int `json:"swap_thrash_deferrals"`
	// SwapDeferrals counts operations whose first pressure deferral was the
	// swap-thrash derate. They used to be miscounted as memory deferrals.
	SwapDeferrals int `json:"swap_deferrals"`
	// IODeferrals counts operations whose first pressure deferral was an
	// fsync stall (resource dimension io).
	IODeferrals                int `json:"io_deferrals"`
	SwapThrashExternalBypasses int `json:"swap_thrash_external_bypasses"`
	// ResourceDeferrals counts operations that live resource-headroom
	// admission held at least once (work_resource_headroom.go).
	ResourceDeferrals int `json:"resource_deferrals"`
	// IdleParked* measure weight returned to the queue by idle leased groups.
	IdleParkedOperations   int   `json:"idle_parked_operations"`
	IdleParkedMilliseconds int64 `json:"idle_parked_ms"`
	// Queue waits of at least queueWaitEvidenceMS with host CPU measured at the
	// first block. IdleHost counts the waits while the host was less than half
	// busy: reserved weight, not CPU, held the agent back.
	QueueWaitsWithCPUEvidence int `json:"queue_waits_with_cpu_evidence"`
	QueueWaitsIdleHost        int `json:"queue_waits_idle_host"`
}

const (
	queueWaitEvidenceMS     = int64(30 * time.Second / time.Millisecond)
	queueIdleHostCPUPercent = 50.0
)

func isQueueBlocker(blocker WorkBlocker) bool {
	return blocker == WorkBlockerCapacity || blocker == WorkBlockerFairness || blocker == WorkBlockerReservation || blocker == WorkBlockerResource
}

// Closed outcomes that classify a cancelled operation as wrapper/agent interrupt.
var wrapperInterruptOutcomes = map[string]struct{}{
	"wrapper_interrupt": {},
	"agent_kill":        {},
	"signal_interrupt":  {},
	"interrupted":       {},
	// Legacy outcome before closed enum ship; still counts for forensics.
	"signal_forwarded": {},
}

// IsWrapperInterruptEvent reports whether a cancelled work event is a closed
// wrapper/agent interrupt (storage-red P5 forensics). Fail closed on ambiguity.
func IsWrapperInterruptEvent(event WorkEvent) bool {
	if event.Event != WorkEventCancelled {
		return false
	}
	outcome := strings.ToLower(strings.TrimSpace(event.Outcome))
	if _, ok := wrapperInterruptOutcomes[outcome]; ok {
		return true
	}
	// Closed tokens only — whole-string equality or exact reason field tokens.
	for _, field := range []string{event.DecisionReason, event.PressureReason, event.Outcome} {
		token := strings.ToLower(strings.TrimSpace(field))
		if _, ok := wrapperInterruptOutcomes[token]; ok {
			return true
		}
	}
	return false
}

// cancellationKind preserves uncertainty in old "interrupted" records. Wait
// duration and CPU pressure alone cannot prove which cancellation cause won.
func cancellationKind(event WorkEvent) string {
	if event.Event != WorkEventCancelled {
		return ""
	}
	for _, field := range []string{event.Outcome, event.DecisionReason, event.PressureReason} {
		token := strings.ToLower(strings.TrimSpace(field))
		if token == "wait_timeout" {
			return "wait_timeout"
		}
		if _, ok := wrapperInterruptOutcomes[token]; ok {
			if token == "interrupted" {
				return "legacy"
			}
			return "signal"
		}
	}
	return ""
}

const (
	WorkBoundedSlowdownP95Target  = 5.0
	WorkP95MinimumSamples         = 20
	WorkSlowdownSLOScope          = "end-to-end"
	WorkPressureConditionedScope  = "host-pressure-excluded"
	WorkPressureConditionedMethod = "subtract-observed-host-pressure-wait-v1"
	// Terminal-runtime samples include completed, failed, and cancelled work
	// with a positive observed runtime. Synthetic owner expiry and zero-runtime
	// cancellation cannot produce a meaningful slowdown denominator.
	WorkSlowdownSLOSampleScope = "terminal-runtime"
)

type WorkClassSLOBreach struct {
	Class       WorkClass `json:"class"`
	ObservedP95 float64   `json:"observed_p95"`
}

type WorkClassSLOSample struct {
	Class   WorkClass `json:"class"`
	Samples int       `json:"samples"`
}

type WorkServiceLevel struct {
	Status                   string               `json:"status"`
	Scope                    string               `json:"scope"`
	SampleScope              string               `json:"sample_scope"`
	TargetP95BoundedSlowdown float64              `json:"target_p95_bounded_slowdown"`
	SamplesRequired          int                  `json:"samples_required"`
	EvaluatedClasses         int                  `json:"evaluated_classes"`
	EvaluatedSamples         []WorkClassSLOSample `json:"evaluated_samples"`
	DeferredClasses          []WorkClassSLOSample `json:"deferred_classes"`
	Breaches                 []WorkClassSLOBreach `json:"breaches"`
}

// WorkPressureConditionedClass is a supplemental per-class view that removes
// only measured host-pressure wait from the end-to-end wait. It is diagnostic
// evidence, never an authority that can replace or promote the end-to-end SLO.
type WorkPressureConditionedClass struct {
	Class                   WorkClass `json:"class"`
	Samples                 int       `json:"samples"`
	PressureAffectedSamples int       `json:"pressure_affected_samples"`
	ExcludedWaitMS          int64     `json:"excluded_wait_ms"`
	P95BoundedSlowdown      float64   `json:"p95_bounded_slowdown"`
	Status                  string    `json:"status"`
}

// WorkPressureConditionedServiceLevel separates scheduler-controllable delay
// from observed host-pressure delay without hiding end-to-end pain. Evidence
// is accepted only for schema-v4 terminal-runtime lifecycles whose queued row
// is inside the requested window and whose decomposition reconciles.
type WorkPressureConditionedServiceLevel struct {
	SchemaVersion               int                            `json:"schema_version"`
	Status                      string                         `json:"status"`
	EvidenceStatus              string                         `json:"evidence_status"`
	Scope                       string                         `json:"scope"`
	SampleScope                 string                         `json:"sample_scope"`
	Method                      string                         `json:"method"`
	InformationalOnly           bool                           `json:"informational_only"`
	EndToEndAuthoritative       bool                           `json:"end_to_end_authoritative"`
	TargetP95BoundedSlowdown    float64                        `json:"target_p95_bounded_slowdown"`
	SamplesRequired             int                            `json:"samples_required"`
	TerminalRuntimeSamples      int                            `json:"terminal_runtime_samples"`
	EligibleSamples             int                            `json:"eligible_samples"`
	WindowBoundarySamples       int                            `json:"window_boundary_samples"`
	LegacySchemaSamples         int                            `json:"legacy_schema_samples"`
	InvalidDecompositionSamples int                            `json:"invalid_decomposition_samples"`
	PressureAffectedSamples     int                            `json:"pressure_affected_samples"`
	ExcludedWaitMS              int64                          `json:"excluded_wait_ms"`
	EvaluatedClasses            int                            `json:"evaluated_classes"`
	EvaluatedSamples            []WorkClassSLOSample           `json:"evaluated_samples"`
	DeferredClasses             []WorkClassSLOSample           `json:"deferred_classes"`
	Breaches                    []WorkClassSLOBreach           `json:"breaches"`
	ByClass                     []WorkPressureConditionedClass `json:"by_class"`
}

// WorkCalibrationCohort keeps rolling slowdown evidence from unlike selector
// and weight revisions out of the same p95. Current marks the most recently
// observed terminal-runtime cohort for a class; it is not a policy authority.
type WorkCalibrationCohort struct {
	Class                  WorkClass `json:"class"`
	Weight                 int       `json:"weight"`
	SchedulingPolicy       string    `json:"scheduling_policy,omitempty"`
	SelectorSchemaVersion  int       `json:"selector_schema_version"`
	TerminalRuntimeSamples int       `json:"terminal_runtime_samples"`
	P95BoundedSlowdown     float64   `json:"p95_bounded_slowdown"`
	Status                 string    `json:"status"`
	Current                bool      `json:"current"`
}

type WorkStats struct {
	SchemaVersion                   int                                 `json:"schema_version"`
	Since                           time.Time                           `json:"since"`
	GeneratedAt                     time.Time                           `json:"generated_at"`
	EventCount                      int                                 `json:"event_count"`
	OperationCount                  int                                 `json:"operation_count"`
	OpenOperations                  int                                 `json:"open_operations"`
	ByClass                         []WorkClassStats                    `json:"by_class"`
	ByToolFamily                    []WorkToolFamilyStats               `json:"by_tool_family"`
	ReviewSignals                   WorkReviewSignals                   `json:"review_signals"`
	ServiceLevel                    WorkServiceLevel                    `json:"service_level"`
	PressureConditionedServiceLevel WorkPressureConditionedServiceLevel `json:"pressure_conditioned_service_level"`
	CalibrationCohorts              []WorkCalibrationCohort             `json:"calibration_cohorts"`
	SwapDerate                      WorkSwapDerateCost                  `json:"swap_derate"`
	WaitAttribution                 WorkWaitAttribution                 `json:"wait_attribution"`
	LeaseCPU                        WorkLeaseCPU                        `json:"lease_cpu"`
}

func SummarizeWorkEvents(events []WorkEvent, since, generatedAt time.Time) WorkStats {
	rawEventCount := len(events)
	events, reconciliationRaceRecoveries := normalizeLateReconciliationTerminals(events)
	classes := AllWorkClasses()
	byClass := make(map[WorkClass]*WorkClassStats, len(classes))
	waits := make(map[WorkClass][]int64, len(classes))
	runtimes := make(map[WorkClass][]int64, len(classes))
	waitToRuntime := make(map[WorkClass][]float64, len(classes))
	boundedSlowdown := make(map[WorkClass][]float64, len(classes))
	conditionedSlowdown := make(map[WorkClass][]float64, len(classes))
	conditionedAffected := make(map[WorkClass]int, len(classes))
	conditionedExcludedWait := make(map[WorkClass]int64, len(classes))
	type cohortKey struct {
		class            WorkClass
		weight           int
		schedulingPolicy string
		selectorSchema   int
	}
	cohortSlowdown := make(map[cohortKey][]float64)
	currentCohort := make(map[WorkClass]cohortKey)
	for _, class := range classes {
		byClass[class] = &WorkClassStats{Class: class}
	}
	type operationState struct {
		class                  WorkClass
		terminal               bool
		pressureSignal         bool
		longWaitSignal         bool
		cancelledSignal        bool
		wrapperInterruptSignal bool
		expiredOwnerSeen       bool
		cacheSignal            bool
		singleflightSeen       bool
		cpuAttribution         string
		leaseWaitMS            int64
		waitRecorded           bool
		waitMS                 int64
		queuedObserved         bool
		initialPressureSignal  bool
		warningDecisionSeen    bool
	}
	operations := map[string]operationState{}
	signals := WorkReviewSignals{
		ExpiredOwnerEvents:           reconciliationRaceRecoveries,
		ReconciliationRaceRecoveries: reconciliationRaceRecoveries,
	}
	conditioned := WorkPressureConditionedServiceLevel{
		SchemaVersion: 1, Status: "insufficient-data", EvidenceStatus: "complete", Scope: WorkPressureConditionedScope,
		SampleScope: WorkSlowdownSLOSampleScope, Method: WorkPressureConditionedMethod,
		InformationalOnly: true, EndToEndAuthoritative: true,
		TargetP95BoundedSlowdown: WorkBoundedSlowdownP95Target, SamplesRequired: WorkP95MinimumSamples,
		EvaluatedSamples: []WorkClassSLOSample{}, DeferredClasses: []WorkClassSLOSample{},
		Breaches: []WorkClassSLOBreach{}, ByClass: []WorkPressureConditionedClass{},
	}
	classifyCPUAttribution := func(event WorkEvent) string {
		if !event.CoordinatedWorkAttributionAvailable || !event.CoordinatedWorkCPUAvailable {
			return "unavailable"
		}
		if event.CoordinatedWorkCPUPercent > 0 {
			return "active"
		}
		return "idle"
	}
	addCPUAttribution := func(classification string, delta int) {
		switch classification {
		case "active":
			signals.CPUDeferralsWithCoordinatedWork += delta
		case "idle":
			signals.CPUDeferralsWithoutCoordinatedWork += delta
		default:
			signals.CPUDeferralsAttributionUnavailable += delta
		}
	}
	recordCohort := func(event WorkEvent, waitMS, runtimeMS int64) {
		if runtimeMS <= 0 {
			return
		}
		key := cohortKey{
			class: event.Class, weight: event.Weight, schedulingPolicy: event.SchedulingPolicy,
			selectorSchema: event.SelectorSchemaVersion,
		}
		cohortSlowdown[key] = append(cohortSlowdown[key], workBoundedSlowdown(waitMS, runtimeMS))
		currentCohort[event.Class] = key
	}
	recordPressureConditioned := func(event WorkEvent, state operationState, waitMS, runtimeMS int64) {
		if runtimeMS <= 0 {
			return
		}
		conditioned.TerminalRuntimeSamples++
		if !state.queuedObserved {
			conditioned.WindowBoundarySamples++
			return
		}
		if event.SchemaVersion < WorkEventSchemaVersion {
			conditioned.LegacySchemaSamples++
			return
		}
		excludedWaitMS := event.PressureWaitMilliseconds
		if state.initialPressureSignal {
			excludedWaitMS += event.AdmissionWaitMilliseconds
		}
		if excludedWaitMS < 0 || excludedWaitMS > waitMS {
			conditioned.InvalidDecompositionSamples++
			return
		}
		conditionedWaitMS := waitMS - excludedWaitMS
		conditionedSlowdown[event.Class] = append(conditionedSlowdown[event.Class], workBoundedSlowdown(conditionedWaitMS, runtimeMS))
		conditioned.EligibleSamples++
		if excludedWaitMS > 0 {
			conditioned.PressureAffectedSamples++
			conditioned.ExcludedWaitMS += excludedWaitMS
			conditionedAffected[event.Class]++
			conditionedExcludedWait[event.Class] += excludedWaitMS
		}
	}
	recordWait := func(event WorkEvent, state *operationState) {
		if state.waitRecorded {
			return
		}
		waitMS := event.WaitMilliseconds
		if waitMS == 0 {
			waitMS = state.leaseWaitMS
		}
		waits[event.Class] = append(waits[event.Class], waitMS)
		state.waitRecorded = true
		state.waitMS = waitMS
		if waitMS >= int64((2*time.Minute)/time.Millisecond) && !state.longWaitSignal {
			signals.LongWaitOperations++
			state.longWaitSignal = true
		}
	}
	for _, event := range events {
		state, known := operations[event.OperationID]
		if !known {
			if stats := byClass[event.Class]; stats != nil {
				stats.Operations++
			}
		}
		state.class = event.Class
		if (event.Event == WorkEventQueued || event.Event == WorkEventReused) && event.RequestedClass != "" {
			signals.ClassReclassifications++
			if (event.RequestedClass == WorkClassTest && event.Class == WorkClassExpressTest) || (event.RequestedClass == WorkClassBuild && event.Class == WorkClassExpressBuild) {
				signals.FullToExpressAdjustments++
			}
			if (event.RequestedClass == WorkClassExpressTest && event.Class == WorkClassTest) || (event.RequestedClass == WorkClassExpressBuild && event.Class == WorkClassBuild) {
				signals.ExpressToFullAdjustments++
			}
		}
		if event.Event == WorkEventQueued {
			state.queuedObserved = true
			if event.PressureDimension != "" {
				state.initialPressureSignal = true
			}
		}
		if !state.warningDecisionSeen {
			switch event.AdmissionDecision {
			case WarningCapacityAdmittedDecision:
				signals.WarningCapacityAdmissions++
				state.warningDecisionSeen = true
			case WarningCapacityDeferredDecision:
				signals.WarningCapacityDeferrals++
				state.warningDecisionSeen = true
			case SwapThrashAdmittedDecision:
				signals.SwapThrashAdmissions++
				state.warningDecisionSeen = true
			case SwapThrashDeferredDecision:
				signals.SwapThrashDeferrals++
				state.warningDecisionSeen = true
			case SwapThrashExternalDecision:
				signals.SwapThrashExternalBypasses++
				state.warningDecisionSeen = true
			case ResourceDeferredDecision:
				signals.ResourceDeferrals++
				state.warningDecisionSeen = true
			}
		}
		stats := byClass[event.Class]
		if stats == nil {
			stats = &WorkClassStats{Class: event.Class}
			byClass[event.Class] = stats
		}
		if !state.pressureSignal {
			if event.PressureDimension == "cpu" {
				signals.CPUOnlyDeferrals++
				state.cpuAttribution = classifyCPUAttribution(event)
				addCPUAttribution(state.cpuAttribution, 1)
				state.pressureSignal = true
			} else if event.PressureDimension == "storage" {
				signals.StorageDeferrals++
				state.pressureSignal = true
			} else if event.PressureDimension == "swap" {
				signals.SwapDeferrals++
				state.pressureSignal = true
			} else if event.PressureDimension == "io" {
				signals.IODeferrals++
				state.pressureSignal = true
			} else if event.PressureDimension != "" {
				signals.MemoryDeferrals++
				state.pressureSignal = true
			}
		} else if event.PressureDimension == "cpu" && state.cpuAttribution == "unavailable" {
			// A queued event can race the first resident attribution refresh. Keep
			// the operation count stable but accept better evidence from its later
			// acquired receipt instead of freezing a transient unavailable result.
			classification := classifyCPUAttribution(event)
			if classification != "unavailable" {
				addCPUAttribution(state.cpuAttribution, -1)
				addCPUAttribution(classification, 1)
				state.cpuAttribution = classification
			}
		}
		if event.BypassedCount > 0 {
			signals.BypassedAdmissions += event.BypassedCount
		}
		if event.Event == WorkEventAcquired && event.ProtectedOperationID == event.OperationID {
			signals.ProtectedAcquisitions++
		}
		if event.IdleParkCount > 0 {
			signals.IdleParkedOperations++
			signals.IdleParkedMilliseconds += event.IdleParkedMilliseconds
		}
		if event.Event == WorkEventOverrideRequested {
			if event.Outcome == "agent_priority_requested" {
				signals.AgentPriorityRequests++
			} else {
				signals.OperatorOverrides++
			}
		}
		if event.Blocker == WorkBlockerReservation {
			signals.ReservationDeferrals++
		}
		if !state.cacheSignal && event.ReuseStatus != "" {
			if event.ReuseStatus == "hit" {
				signals.CacheHits++
			}
			if event.ReuseStatus == "miss" {
				signals.CacheMisses++
			}
			state.cacheSignal = true
		}
		if !state.singleflightSeen && event.SingleflightWaitMS > 0 {
			signals.SingleflightWaits++
			state.singleflightSeen = true
		}
		switch event.Event {
		case WorkEventAcquired:
			stats.Acquired++
			state.leaseWaitMS = event.WaitMilliseconds
			if isQueueBlocker(event.Blocker) && event.QueueWaitMilliseconds >= queueWaitEvidenceMS && event.QueueHostCPUAvailable {
				signals.QueueWaitsWithCPUEvidence++
				if event.QueueHostCPUPercent < queueIdleHostCPUPercent {
					signals.QueueWaitsIdleHost++
				}
			}
		case WorkEventReacquired:
			state.leaseWaitMS = event.WaitMilliseconds
		case WorkEventStarted:
			waitMS := event.WaitMilliseconds
			if waitMS == 0 {
				waitMS = state.leaseWaitMS
			}
			waits[event.Class] = append(waits[event.Class], waitMS)
			state.waitRecorded = true
			state.waitMS = waitMS
			if waitMS >= int64((2*time.Minute)/time.Millisecond) && !state.longWaitSignal {
				signals.LongWaitOperations++
				state.longWaitSignal = true
			}
		case WorkEventCompleted:
			if !state.terminal {
				recordWait(event, &state)
				stats.Completed++
				state.terminal = true
				runtimes[event.Class] = append(runtimes[event.Class], event.RuntimeMillis)
				recordWorkRatios(waitToRuntime, boundedSlowdown, event.Class, state.waitMS, event.RuntimeMillis)
				recordCohort(event, state.waitMS, event.RuntimeMillis)
				recordPressureConditioned(event, state, state.waitMS, event.RuntimeMillis)
			}
		case WorkEventFailed:
			if !state.terminal {
				recordWait(event, &state)
				stats.Failed++
				state.terminal = true
				runtimes[event.Class] = append(runtimes[event.Class], event.RuntimeMillis)
				recordWorkRatios(waitToRuntime, boundedSlowdown, event.Class, state.waitMS, event.RuntimeMillis)
				recordCohort(event, state.waitMS, event.RuntimeMillis)
				recordPressureConditioned(event, state, state.waitMS, event.RuntimeMillis)
			}
		case WorkEventCancelled:
			if !state.terminal {
				recordWait(event, &state)
				stats.Cancelled++
				if !state.cancelledSignal {
					signals.CancelledOperations++
					state.cancelledSignal = true
				}
				if !state.wrapperInterruptSignal && IsWrapperInterruptEvent(event) {
					signals.WrapperInterruptOperations++
					state.wrapperInterruptSignal = true
				}
				switch cancellationKind(event) {
				case "signal":
					signals.SignalCancelOperations++
				case "wait_timeout":
					signals.WaitTimeoutOperations++
				case "legacy":
					signals.LegacyInterruptOperations++
				}
				state.terminal = true
				runtimes[event.Class] = append(runtimes[event.Class], event.RuntimeMillis)
				recordWorkRatios(waitToRuntime, boundedSlowdown, event.Class, state.waitMS, event.RuntimeMillis)
				recordCohort(event, state.waitMS, event.RuntimeMillis)
				recordPressureConditioned(event, state, state.waitMS, event.RuntimeMillis)
			}
		case WorkEventExpired:
			if !state.expiredOwnerSeen {
				signals.ExpiredOwnerEvents++
				state.expiredOwnerSeen = true
			}
			if !state.terminal {
				recordWait(event, &state)
				stats.Expired++
				state.terminal = true
			}
		case WorkEventReused:
			if !state.terminal {
				stats.Reused++
				state.terminal = true
			}
		}
		operations[event.OperationID] = state
	}
	resultClasses := make([]WorkClassStats, 0, len(classes))
	serviceLevel := WorkServiceLevel{
		Status: "insufficient-data", Scope: WorkSlowdownSLOScope, SampleScope: WorkSlowdownSLOSampleScope,
		TargetP95BoundedSlowdown: WorkBoundedSlowdownP95Target, SamplesRequired: WorkP95MinimumSamples,
		EvaluatedSamples: []WorkClassSLOSample{}, DeferredClasses: []WorkClassSLOSample{}, Breaches: []WorkClassSLOBreach{},
	}
	for _, class := range classes {
		stats := byClass[class]
		stats.Wait = durationStats(waits[class])
		stats.Runtime = durationStats(runtimes[class])
		stats.WaitToRuntime = ratioStats(waitToRuntime[class])
		stats.BoundedSlowdown = ratioStats(boundedSlowdown[class])
		samples := len(boundedSlowdown[class])
		if samples >= WorkP95MinimumSamples {
			serviceLevel.EvaluatedClasses++
			serviceLevel.EvaluatedSamples = append(serviceLevel.EvaluatedSamples, WorkClassSLOSample{Class: class, Samples: samples})
			if stats.BoundedSlowdown.P95 > WorkBoundedSlowdownP95Target {
				serviceLevel.Breaches = append(serviceLevel.Breaches, WorkClassSLOBreach{Class: class, ObservedP95: stats.BoundedSlowdown.P95})
			}
		} else if samples > 0 {
			serviceLevel.DeferredClasses = append(serviceLevel.DeferredClasses, WorkClassSLOSample{Class: class, Samples: samples})
		}
		if stats.Operations == 0 {
			if len(conditionedSlowdown[class]) == 0 {
				continue
			}
		}
		if stats.Operations > 0 {
			resultClasses = append(resultClasses, *stats)
		}
		conditionedValues := conditionedSlowdown[class]
		if len(conditionedValues) > 0 {
			p95 := ratioStats(conditionedValues).P95
			status := "deferred"
			if len(conditionedValues) >= WorkP95MinimumSamples {
				conditioned.EvaluatedClasses++
				conditioned.EvaluatedSamples = append(conditioned.EvaluatedSamples, WorkClassSLOSample{Class: class, Samples: len(conditionedValues)})
				status = "met"
				if p95 > WorkBoundedSlowdownP95Target {
					status = "breached"
					conditioned.Breaches = append(conditioned.Breaches, WorkClassSLOBreach{Class: class, ObservedP95: p95})
				}
			} else {
				conditioned.DeferredClasses = append(conditioned.DeferredClasses, WorkClassSLOSample{Class: class, Samples: len(conditionedValues)})
			}
			conditioned.ByClass = append(conditioned.ByClass, WorkPressureConditionedClass{
				Class: class, Samples: len(conditionedValues), PressureAffectedSamples: conditionedAffected[class],
				ExcludedWaitMS: conditionedExcludedWait[class], P95BoundedSlowdown: p95, Status: status,
			})
		}
	}
	if serviceLevel.EvaluatedClasses > 0 {
		serviceLevel.Status = "met"
		if len(serviceLevel.Breaches) > 0 {
			serviceLevel.Status = "breached"
		}
	}
	if conditioned.EvaluatedClasses > 0 {
		conditioned.Status = "met"
		if len(conditioned.Breaches) > 0 {
			conditioned.Status = "breached"
		}
	}
	if conditioned.InvalidDecompositionSamples > 0 {
		conditioned.EvidenceStatus = "invalid"
	} else if conditioned.WindowBoundarySamples+conditioned.LegacySchemaSamples > 0 {
		conditioned.EvidenceStatus = "partial"
	}
	open := 0
	for _, state := range operations {
		if !state.terminal {
			open++
		}
	}
	signals.IncompleteOperations = open
	cohorts := make([]WorkCalibrationCohort, 0, len(cohortSlowdown))
	for key, values := range cohortSlowdown {
		p95 := ratioStats(values).P95
		status := "deferred"
		if len(values) >= WorkP95MinimumSamples {
			status = "met"
			if p95 > WorkBoundedSlowdownP95Target {
				status = "breached"
			}
		}
		cohorts = append(cohorts, WorkCalibrationCohort{
			Class: key.class, Weight: key.weight, SchedulingPolicy: key.schedulingPolicy,
			SelectorSchemaVersion: key.selectorSchema, TerminalRuntimeSamples: len(values),
			P95BoundedSlowdown: p95, Status: status, Current: currentCohort[key.class] == key,
		})
	}
	classRank := make(map[WorkClass]int, len(classes))
	for index, class := range classes {
		classRank[class] = index
	}
	sort.Slice(cohorts, func(i, j int) bool {
		left, right := cohorts[i], cohorts[j]
		if classRank[left.Class] != classRank[right.Class] {
			return classRank[left.Class] < classRank[right.Class]
		}
		if left.Current != right.Current {
			return left.Current
		}
		if left.SelectorSchemaVersion != right.SelectorSchemaVersion {
			return left.SelectorSchemaVersion > right.SelectorSchemaVersion
		}
		if left.Weight != right.Weight {
			return left.Weight < right.Weight
		}
		return left.SchedulingPolicy < right.SchedulingPolicy
	})
	swapDerate := summarizeSwapDerate(events, since, generatedAt)
	waitAttribution := summarizeWaitAttribution(events)
	relateSwapDerateToAllWait(&swapDerate, waitAttribution)
	return WorkStats{
		SchemaVersion: WorkEventSchemaVersion,
		Since:         since.UTC(), GeneratedAt: generatedAt.UTC(), EventCount: rawEventCount,
		OperationCount: len(operations), OpenOperations: open, ByClass: resultClasses,
		ReviewSignals: signals, ServiceLevel: serviceLevel,
		PressureConditionedServiceLevel: conditioned, CalibrationCohorts: cohorts,
		SwapDerate: swapDerate, WaitAttribution: waitAttribution,
		LeaseCPU: summarizeLeaseCPU(events), ByToolFamily: summarizeToolFamilies(events),
	}
}

func recordWorkRatios(waitToRuntime, boundedSlowdown map[WorkClass][]float64, class WorkClass, waitMS, runtimeMS int64) {
	if runtimeMS <= 0 {
		return
	}
	waitToRuntime[class] = append(waitToRuntime[class], float64(waitMS)/float64(runtimeMS))
	boundedSlowdown[class] = append(boundedSlowdown[class], workBoundedSlowdown(waitMS, runtimeMS))
}

func workBoundedSlowdown(waitMS, runtimeMS int64) float64 {
	if runtimeMS <= 0 {
		return 0
	}
	denominator := max(float64(runtimeMS), float64((10*time.Second)/time.Millisecond))
	return float64(waitMS+runtimeMS) / denominator
}

func ratioStats(values []float64) WorkRatioStats {
	if len(values) == 0 {
		return WorkRatioStats{}
	}
	ordered := append([]float64(nil), values...)
	sort.Float64s(ordered)
	var total float64
	for _, value := range ordered {
		total += value
	}
	p95 := (len(ordered)*95 + 99) / 100
	return WorkRatioStats{Average: total / float64(len(ordered)), P95: ordered[p95-1], Maximum: ordered[len(ordered)-1]}
}

func durationStats(values []int64) WorkDurationStats {
	if len(values) == 0 {
		return WorkDurationStats{}
	}
	ordered := append([]int64(nil), values...)
	sort.Slice(ordered, func(i, j int) bool { return ordered[i] < ordered[j] })
	var total int64
	for _, value := range ordered {
		total += value
	}
	p95 := (len(ordered)*95 + 99) / 100
	return WorkDurationStats{AverageMS: total / int64(len(ordered)), P95MS: ordered[p95-1], MaximumMS: ordered[len(ordered)-1]}
}

// workHostIdentityCreating holds a channel for each identity this process is
// creating. The channel closes when that creation ends, so the callers that
// found no identity wake together and read it, instead of queueing one by one.
var (
	workHostIdentityMu       sync.Mutex
	workHostIdentityCreating = map[string]chan struct{}{}
)

// workHostIdentity returns the random per-state identity that separates hosts
// without recording a hostname, user name, network address, or hardware
// serial number.
//
// The identity is written once, by an atomic rename, and never rewritten, so
// a reader sees no file or the whole file and needs no lock. Only creation
// takes the file lock. Every work event append reads the identity, so a lock
// on the read path made concurrent appends queue on it and share its 1 s
// deadline: on a CPU-saturated host the queue ran out and the append, and the
// work run, failed.
func workHostIdentity(dir string) (string, error) {
	path := filepath.Join(dir, "work-host-id")
	for {
		if id, err := readWorkHostIdentity(path); !errors.Is(err, os.ErrNotExist) {
			return id, err
		}
		workHostIdentityMu.Lock()
		creating, busy := workHostIdentityCreating[path]
		if !busy {
			creating = make(chan struct{})
			workHostIdentityCreating[path] = creating
		}
		workHostIdentityMu.Unlock()
		if !busy {
			return createWorkHostIdentity(dir, path, creating)
		}
		// Read again when the creation ends. If it failed, this caller tries.
		<-creating
	}
}

func createWorkHostIdentity(dir, path string, creating chan struct{}) (string, error) {
	defer func() {
		workHostIdentityMu.Lock()
		delete(workHostIdentityCreating, path)
		workHostIdentityMu.Unlock()
		close(creating)
	}()
	if err := os.MkdirAll(dir, 0700); err != nil {
		return "", err
	}
	unlock, err := filelock.AcquireContext(context.Background(), path, workHostIdentityLockTimeout)
	if err != nil {
		return "", fmt.Errorf("lock work host identity: %w", err)
	}
	defer unlock()
	// Another process can have created it while this one waited.
	if id, err := readWorkHostIdentity(path); !errors.Is(err, os.ErrNotExist) {
		return id, err
	}
	var id [16]byte
	if _, err := rand.Read(id[:]); err != nil {
		return "", err
	}
	value := hex.EncodeToString(id[:])
	if err := atomicWrite(path, []byte(value+"\n"), 0600); err != nil {
		return "", err
	}
	return value, nil
}

// readWorkHostIdentity reads an existing identity. It returns an error that
// matches os.ErrNotExist when there is none yet.
func readWorkHostIdentity(path string) (string, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return "", err
	}
	if !info.Mode().IsRegular() || info.Mode().Perm()&0077 != 0 || info.Size() > 64 {
		return "", errors.New("invalid work host identity authority")
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	id := strings.TrimSpace(string(raw))
	if !validPrivateID(id) {
		return "", errors.New("invalid work host identity")
	}
	return id, nil
}
