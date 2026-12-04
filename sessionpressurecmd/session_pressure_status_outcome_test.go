package sessionpressurecmd

import (
	"os"
	"testing"
)

func TestStatusReportClassifiesAttentionAsGateNotSatisfied(t *testing.T) {
	for _, jsonOutput := range []bool{false, true} {
		// Healthy report exits 0 without gateNotSatisfied.
		gOK := &Flags{JSON: jsonOutput}
		code, _, _ := captureMainOutput(t, func() int {
			return emitPressureStatusReport(gOK, map[string]any{"ok": true}, "ok\n", true, false)
		})
		if code != 0 || gOK.gateNotSatisfied {
			t.Fatalf("json=%t ok report: exit=%d gate=%t", jsonOutput, code, gOK.gateNotSatisfied)
		}

		// Completed unhealthy or pending-recovery report keeps exit 1 and
		// sets gateNotSatisfied so telemetry avoids command_failure noise.
		gGate := &Flags{JSON: jsonOutput}
		code, _, _ = captureMainOutput(t, func() int {
			return emitPressureStatusReport(gGate, map[string]any{"ok": false}, "recovery_hint=true\n", false, false)
		})
		if code != 1 || !gGate.gateNotSatisfied {
			t.Fatalf("json=%t attention report: exit=%d gate=%t", jsonOutput, code, gGate.gateNotSatisfied)
		}

		// A live sampling or recovery-load failure remains a command failure.
		gErr := &Flags{JSON: jsonOutput}
		code, _, _ = captureMainOutput(t, func() int {
			return emitPressureStatusReport(gErr, map[string]any{"ok": false}, "sample_error\n", false, true)
		})
		if code != 1 || gErr.gateNotSatisfied {
			t.Fatalf("json=%t runtime error became gate finding: exit=%d gate=%t", jsonOutput, code, gErr.gateNotSatisfied)
		}
	}

	// JSON encoding failure remains a command failure.
	gEnc := &Flags{JSON: true}
	code, _, _ := captureMainOutput(t, func() int {
		return emitPressureStatusReport(gEnc, make(chan int), "", false, false)
	})
	if code != 1 || gEnc.gateNotSatisfied {
		t.Fatalf("encoding error became gate finding: exit=%d gate=%t", code, gEnc.gateNotSatisfied)
	}
}

func TestStatusOutputFailureRemainsCommandFailure(t *testing.T) {
	for _, jsonOutput := range []bool{false, true} {
		func() {
			closed, err := os.CreateTemp(t.TempDir(), "closed-status-output")
			if err != nil {
				t.Fatal(err)
			}
			if err := closed.Close(); err != nil {
				t.Fatal(err)
			}
			previous := os.Stdout
			os.Stdout = closed
			defer func() { os.Stdout = previous }()
			g := &Flags{JSON: jsonOutput}
			code := emitPressureStatusReport(g, map[string]any{"ok": false}, "recovery_hint=true\n", false, false)
			if code != 1 || g.gateNotSatisfied {
				t.Fatalf("json=%t output error became gate finding: exit=%d gate=%t", jsonOutput, code, g.gateNotSatisfied)
			}
		}()
	}
}

func TestMainWithOutcomeReportsHealthyHelpWithoutGateFlag(t *testing.T) {
	code, gate := MainWithOutcome(false, []string{"--help"})
	if code != 0 || gate {
		t.Fatalf("MainWithOutcome(--help) = (%d, %t), want (0, false)", code, gate)
	}
}
