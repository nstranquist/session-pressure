package sessionpressure

import (
	"context"
	"errors"
)

type remoteWorkOutcome struct {
	OutcomeClass string
	ReasonCode   string
	DetailCode   string
	ErrorCode    string
}

// classifyRemoteWorkOutcome maps a completed remote_work_finished run into the
// closed telemetry outcome vocabulary without importing the factory. It
// distinguishes runner/transport/stage errors (resultErr != nil or unconfirmed
// SSH exit 255) from wrapped build/test/vet child nonzero exits.
func classifyRemoteWorkOutcome(exitCode int, resultErr error, stage string, cleanupSafe bool) remoteWorkOutcome {
	if resultErr == nil && exitCode == 0 {
		return remoteWorkOutcome{
			OutcomeClass: "success",
			ReasonCode:   "none",
		}
	}
	if exitCode >= 11 && exitCode <= 15 {
		return remoteWorkOutcome{
			OutcomeClass: "policy_block",
			ReasonCode:   "policy_denied",
			DetailCode:   "remote_policy_denied",
			ErrorCode:    "REMOTE_POLICY_DENIED",
		}
	}
	if errors.Is(resultErr, context.Canceled) {
		return remoteWorkOutcome{
			OutcomeClass: "cancelled",
			ReasonCode:   "interrupted",
			DetailCode:   "remote_work_cancelled",
			ErrorCode:    "REMOTE_WORK_CANCELLED",
		}
	}
	if errors.Is(resultErr, context.DeadlineExceeded) {
		return remoteWorkOutcome{
			OutcomeClass: "timeout",
			ReasonCode:   "deadline_exceeded",
			DetailCode:   "remote_work_timeout",
			ErrorCode:    "REMOTE_WORK_TIMEOUT",
		}
	}
	if resultErr != nil {
		switch stage {
		case "source_upload_ms":
			return remoteWorkOutcome{
				OutcomeClass: "dependency_unavailable",
				ReasonCode:   "dependency_launch",
				DetailCode:   "remote_source_upload_failed",
				ErrorCode:    "REMOTE_SOURCE_UPLOAD_FAILED",
			}
		case "artifact_download_ms":
			return remoteWorkOutcome{
				OutcomeClass: "dependency_unavailable",
				ReasonCode:   "dependency_launch",
				DetailCode:   "remote_artifact_download_failed",
				ErrorCode:    "REMOTE_ARTIFACT_DOWNLOAD_FAILED",
			}
		case "runner_wait_and_run_ms":
			return remoteWorkOutcome{
				OutcomeClass: "dependency_unavailable",
				ReasonCode:   "dependency_launch",
				DetailCode:   "remote_runner_transport_failed",
				ErrorCode:    "REMOTE_RUNNER_TRANSPORT_FAILED",
			}
		default:
			return remoteWorkOutcome{
				OutcomeClass: "command_failure",
				ReasonCode:   "nonzero_exit",
				DetailCode:   "remote_preparation_failed",
				ErrorCode:    "REMOTE_PREPARATION_FAILED",
			}
		}
	}
	// resultErr == nil and exitCode != 0.
	switch {
	case exitCode == 255 && !cleanupSafe:
		return remoteWorkOutcome{
			OutcomeClass: "dependency_unavailable",
			ReasonCode:   "dependency_launch",
			DetailCode:   "remote_ssh_transport_failed",
			ErrorCode:    "REMOTE_SSH_TRANSPORT_FAILED",
		}
	case exitCode == 2:
		return remoteWorkOutcome{
			OutcomeClass: "user_input",
			ReasonCode:   "invalid_input",
			DetailCode:   "remote_child_invalid_input",
			ErrorCode:    "REMOTE_CHILD_INVALID_INPUT",
		}
	case exitCode == 124:
		return remoteWorkOutcome{
			OutcomeClass: "timeout",
			ReasonCode:   "deadline_exceeded",
			DetailCode:   "remote_command_timeout",
			ErrorCode:    "REMOTE_WORK_TIMEOUT",
		}
	case exitCode == 126 || exitCode == 127:
		return remoteWorkOutcome{
			OutcomeClass: "dependency_unavailable",
			ReasonCode:   "dependency_launch",
			DetailCode:   "remote_child_dependency_launch",
			ErrorCode:    "REMOTE_CHILD_DEPENDENCY_LAUNCH",
		}
	case exitCode == 130 || exitCode == 143 || exitCode < 0:
		return remoteWorkOutcome{
			OutcomeClass: "cancelled",
			ReasonCode:   "interrupted",
			DetailCode:   "remote_command_interrupted",
			ErrorCode:    "REMOTE_WORK_CANCELLED",
		}
	default:
		// The remote runner completed cleanly and reported the wrapped
		// build/test/vet command's own nonzero exit code.
		return remoteWorkOutcome{
			OutcomeClass: "expected_negative",
			ReasonCode:   "gate_not_satisfied",
			DetailCode:   "remote_child_nonzero_exit",
			ErrorCode:    "REMOTE_CHILD_NONZERO_EXIT",
		}
	}
}

func applyRemoteWorkOutcome(event map[string]any, outcome remoteWorkOutcome) {
	event["outcome_class"] = outcome.OutcomeClass
	event["reason_code"] = outcome.ReasonCode
	if outcome.DetailCode != "" {
		event["detail_code"] = outcome.DetailCode
	}
	if outcome.ErrorCode != "" {
		event["error_code"] = outcome.ErrorCode
	}
}

func classifyControlExitFallback(exitCode int, failed bool) remoteWorkOutcome {
	if exitCode == 0 && !failed {
		return remoteWorkOutcome{OutcomeClass: "success", ReasonCode: "none"}
	}
	if exitCode == 0 && failed {
		return remoteWorkOutcome{
			OutcomeClass: "command_failure",
			ReasonCode:   "nonzero_exit",
			DetailCode:   "control_event_failed",
			ErrorCode:    "CONTROL_EVENT_FAILED",
		}
	}
	return classifyRemoteWorkOutcome(exitCode, nil, "", true)
}

func controlExitCode(v any) (int, bool) {
	switch n := v.(type) {
	case int:
		return n, true
	case int64:
		return int(n), true
	case float64:
		if n != float64(int(n)) {
			return 0, false
		}
		return int(n), true
	default:
		return 0, false
	}
}
