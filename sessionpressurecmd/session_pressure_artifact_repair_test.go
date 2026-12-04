package sessionpressurecmd

import (
	"testing"

	"github.com/nstranquist/session-pressure/internal/telemetry"
	"github.com/nstranquist/session-pressure/sessionpressure"
)

func TestArtifactRepairAttrsUseOctalDigits(t *testing.T) {
	attrs := artifactRepairAttrs(sessionpressure.ArtifactModeRepair{Repaired: true, FileModeBefore: 0o755, DirModeBefore: 0o711})
	if attrs["file_mode_before"] != int64(755) || attrs["dir_mode_before"] != int64(711) || len(attrs) != 2 {
		t.Fatalf("attrs = %#v", attrs)
	}
	ok := true
	event := telemetry.Event{SchemaVersion: 1, Event: telemetry.ArtifactRepairEvent, TS: "2026-12-04T00:00:00Z", Source: telemetry.ProductSourceID, Surface: "session-pressure", OK: &ok, Privacy: "local", Attrs: attrs}
	if problems := telemetry.ValidateEventPrivacy(event); len(problems) > 0 {
		t.Fatalf("artifact repair row fails privacy validation: %v", problems)
	}
}
