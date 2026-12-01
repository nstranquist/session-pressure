package sessionpressure

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/nstranquist/session-pressure/internal/telemetry"
)

func TestClassifyRemoteWorkOutcome(t *testing.T) {
	// Closed vocabulary mirrored from nicos-contracts/telemetry/outcome.go.
	validClasses := map[string]bool{
		"success": true, "expected_negative": true,
		"dependency_unavailable": true, "user_input": true,
		"policy_block": true, "timeout": true,
		"command_failure": true, "internal_defect": true,
		"cancelled": true,
	}
	validReasons := map[string]bool{
		"none": true, "gate_not_satisfied": true, "dependency_launch": true,
		"invalid_input": true, "policy_denied": true, "deadline_exceeded": true,
		"nonzero_exit": true, "panic_recovered": true, "interrupted": true,
		"capacity_unavailable": true,
	}

	cases := []struct {
		name        string
		exitCode    int
		resultErr   error
		stage       string
		cleanupSafe bool
		wantClass   string
		wantReason  string
		wantDetail  string
		wantErrCode string
	}{
		{
			name: "success", exitCode: 0, stage: "runner_wait_and_run_ms", cleanupSafe: true,
			wantClass: "success", wantReason: "none",
		},
		{
			name: "child_test_or_build_exit_1", exitCode: 1, stage: "runner_wait_and_run_ms", cleanupSafe: true,
			wantClass: "expected_negative", wantReason: "gate_not_satisfied",
			wantDetail: "remote_child_nonzero_exit", wantErrCode: "REMOTE_CHILD_NONZERO_EXIT",
		},
		{
			name: "child_nonzero_exit_3", exitCode: 3, stage: "runner_wait_and_run_ms", cleanupSafe: true,
			wantClass: "expected_negative", wantReason: "gate_not_satisfied",
			wantDetail: "remote_child_nonzero_exit", wantErrCode: "REMOTE_CHILD_NONZERO_EXIT",
		},
		{
			name: "child_invalid_input_exit_2", exitCode: 2, stage: "runner_wait_and_run_ms", cleanupSafe: true,
			wantClass: "user_input", wantReason: "invalid_input",
			wantDetail: "remote_child_invalid_input", wantErrCode: "REMOTE_CHILD_INVALID_INPUT",
		},
		{
			name: "child_timeout_exit_124", exitCode: 124, stage: "runner_wait_and_run_ms", cleanupSafe: true,
			wantClass: "timeout", wantReason: "deadline_exceeded",
			wantDetail: "remote_command_timeout", wantErrCode: "REMOTE_WORK_TIMEOUT",
		},
		{
			name: "child_dependency_launch_127", exitCode: 127, stage: "runner_wait_and_run_ms", cleanupSafe: true,
			wantClass: "dependency_unavailable", wantReason: "dependency_launch",
			wantDetail: "remote_child_dependency_launch", wantErrCode: "REMOTE_CHILD_DEPENDENCY_LAUNCH",
		},
		{
			name: "child_interrupted_130", exitCode: 130, stage: "runner_wait_and_run_ms", cleanupSafe: true,
			wantClass: "cancelled", wantReason: "interrupted",
			wantDetail: "remote_command_interrupted", wantErrCode: "REMOTE_WORK_CANCELLED",
		},
		{
			name: "child_signal_negative_exit", exitCode: -1, stage: "runner_wait_and_run_ms", cleanupSafe: false,
			wantClass: "cancelled", wantReason: "interrupted",
			wantDetail: "remote_command_interrupted", wantErrCode: "REMOTE_WORK_CANCELLED",
		},
		{
			name: "ssh_transport_exit_255_unconfirmed", exitCode: 255, stage: "runner_wait_and_run_ms", cleanupSafe: false,
			wantClass: "dependency_unavailable", wantReason: "dependency_launch",
			wantDetail: "remote_ssh_transport_failed", wantErrCode: "REMOTE_SSH_TRANSPORT_FAILED",
		},
		{
			name: "policy_refusal_exit_11", exitCode: workExitPolicyDenied, resultErr: errors.New("refused"), stage: "preparation_ms",
			wantClass: "policy_block", wantReason: "policy_denied",
			wantDetail: "remote_policy_denied", wantErrCode: "REMOTE_POLICY_DENIED",
		},
		{
			name: "context_canceled", exitCode: 1, resultErr: context.Canceled, stage: "source_upload_ms",
			wantClass: "cancelled", wantReason: "interrupted",
			wantDetail: "remote_work_cancelled", wantErrCode: "REMOTE_WORK_CANCELLED",
		},
		{
			name: "context_deadline_exceeded", exitCode: 1, resultErr: context.DeadlineExceeded, stage: "runner_wait_and_run_ms",
			wantClass: "timeout", wantReason: "deadline_exceeded",
			wantDetail: "remote_work_timeout", wantErrCode: "REMOTE_WORK_TIMEOUT",
		},
		{
			name: "source_upload_error", exitCode: 1, resultErr: errors.New("broken pipe"), stage: "source_upload_ms",
			wantClass: "dependency_unavailable", wantReason: "dependency_launch",
			wantDetail: "remote_source_upload_failed", wantErrCode: "REMOTE_SOURCE_UPLOAD_FAILED",
		},
		{
			name: "runner_transport_error", exitCode: 1, resultErr: errors.New("runner output identity or offset mismatch"), stage: "runner_wait_and_run_ms",
			wantClass: "dependency_unavailable", wantReason: "dependency_launch",
			wantDetail: "remote_runner_transport_failed", wantErrCode: "REMOTE_RUNNER_TRANSPORT_FAILED",
		},
		{
			name: "artifact_download_error", exitCode: 1, resultErr: errors.New("checksum mismatch"), stage: "artifact_download_ms",
			wantClass: "dependency_unavailable", wantReason: "dependency_launch",
			wantDetail: "remote_artifact_download_failed", wantErrCode: "REMOTE_ARTIFACT_DOWNLOAD_FAILED",
		},
		{
			name: "local_preparation_error", exitCode: 1, resultErr: errors.New("permission denied"), stage: "preparation_ms",
			wantClass: "command_failure", wantReason: "nonzero_exit",
			wantDetail: "remote_preparation_failed", wantErrCode: "REMOTE_PREPARATION_FAILED",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := classifyRemoteWorkOutcome(tc.exitCode, tc.resultErr, tc.stage, tc.cleanupSafe)
			if got.OutcomeClass != tc.wantClass || got.ReasonCode != tc.wantReason || got.DetailCode != tc.wantDetail || got.ErrorCode != tc.wantErrCode {
				t.Fatalf("got %+v, want class=%q reason=%q detail=%q error=%q", got, tc.wantClass, tc.wantReason, tc.wantDetail, tc.wantErrCode)
			}
			if !validClasses[got.OutcomeClass] {
				t.Fatalf("outcome_class %q outside closed vocabulary", got.OutcomeClass)
			}
			if !validReasons[got.ReasonCode] {
				t.Fatalf("reason_code %q outside closed vocabulary", got.ReasonCode)
			}
		})
	}
}

func TestRecordControlEventEmitsClosedOutcomeAndErrorCode(t *testing.T) {
	dir := t.TempDir()
	event := map[string]any{
		"event":     "remote_work_finished",
		"operation": "test",
		"exit_code": 1,
		"failed":    true,
	}
	applyRemoteWorkOutcome(event, classifyRemoteWorkOutcome(1, nil, "runner_wait_and_run_ms", true))
	recordControlEvent(dir, event)

	// Also exercise defensive fallback when a caller sets exit_code without
	// explicitly calling applyRemoteWorkOutcome.
	recordControlEvent(dir, map[string]any{
		"event":     "remote_work_finished",
		"operation": "build",
		"exit_code": 1,
		"failed":    true,
	})

	// And verify failed=true with exit_code=0 still emits ok=false and a closed class.
	recordControlEvent(dir, map[string]any{
		"event":     "remote_work_finished",
		"operation": "build",
		"exit_code": 0,
		"failed":    true,
	})

	raw, err := os.ReadFile(filepath.Join(dir, "work-control-events.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	lines := splitNonEmptyLines(raw)
	if len(lines) != 3 {
		t.Fatalf("expected 3 control events, got %d", len(lines))
	}
	for i, line := range lines {
		var row struct {
			SchemaVersion int            `json:"schema_version"`
			Event         string         `json:"event"`
			TS            string         `json:"ts"`
			Source        string         `json:"source"`
			Surface       string         `json:"surface"`
			Command       string         `json:"command"`
			OK            *bool          `json:"ok"`
			ErrorCode     string         `json:"error_code"`
			Privacy       string         `json:"privacy"`
			Attrs         map[string]any `json:"attrs"`
		}
		if err := json.Unmarshal(line, &row); err != nil {
			t.Fatalf("line %d unmarshal: %v", i, err)
		}
		if row.OK == nil || *row.OK {
			t.Fatalf("line %d expected ok=false, got %v", i, row.OK)
		}
		if row.ErrorCode == "" {
			t.Fatalf("line %d missing top-level error_code", i)
		}
		if oc, _ := row.Attrs["outcome_class"].(string); oc == "" || oc == "unknown_new" {
			t.Fatalf("line %d unmapped outcome_class %q", i, oc)
		}
		if rc, _ := row.Attrs["reason_code"].(string); rc == "" || rc == "unmapped_nonzero" {
			t.Fatalf("line %d unmapped reason_code %q", i, rc)
		}
		if dc, _ := row.Attrs["detail_code"].(string); dc == "" {
			t.Fatalf("line %d missing detail_code", i)
		}
		ev := telemetry.Event{
			SchemaVersion: row.SchemaVersion,
			Event:         row.Event,
			TS:            row.TS,
			Source:        row.Source,
			Surface:       row.Surface,
			Command:       row.Command,
			OK:            row.OK,
			Privacy:       row.Privacy,
			Attrs:         row.Attrs,
		}
		if v := telemetry.ValidateEventPrivacy(ev); len(v) > 0 {
			t.Fatalf("line %d failed privacy validation: %+v", i, v)
		}
	}
}

func splitNonEmptyLines(raw []byte) [][]byte {
	var out [][]byte
	start := 0
	for i, b := range raw {
		if b == '\n' {
			if i > start {
				out = append(out, raw[start:i])
			}
			start = i + 1
		}
	}
	if start < len(raw) {
		out = append(out, raw[start:])
	}
	return out
}
