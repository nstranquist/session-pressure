package hostcleanup

import (
	"testing"
	"time"
)

func TestAuditActionsSQLiteChecksEveryRow(t *testing.T) {
	dir := t.TempDir()
	if empty := AuditActionsSQLite(dir); empty.Files != 0 || empty.Rows != 0 {
		t.Fatalf("missing ledger = %+v", empty)
	}
	if err := appendAction(dir, Action{SchemaVersion: SchemaVersion, ID: "act-1", Timestamp: time.Now().UTC(), Result: "planned"}); err != nil {
		t.Fatal(err)
	}
	// An action without an id breaks ReadActions, so the audit rejects it.
	if err := appendAction(dir, Action{SchemaVersion: SchemaVersion, Timestamp: time.Now().UTC(), Result: "planned"}); err != nil {
		t.Fatal(err)
	}
	audit := AuditActionsSQLite(dir)
	if audit.Files < 1 || audit.Rows != 2 || audit.ValidationErrors != 1 || audit.ParseErrors != 0 || audit.InsecureFiles != 0 {
		t.Fatalf("cleanup ledger audit = %+v, want rows=2 validation=1", audit)
	}
}
