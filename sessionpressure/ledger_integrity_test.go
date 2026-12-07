package sessionpressure

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestAuditSQLiteLedgersCountRowsAndFaults(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	telemetry := NewTelemetryStore(dir)
	telemetry.Now = func() time.Time { return now }
	if err := telemetry.AppendEvent(historyHeartbeat(now.Add(-time.Hour), 1)); err != nil {
		t.Fatal(err)
	}
	if err := telemetry.AppendAction(Action{Timestamp: now.Add(-30 * time.Minute), Kind: "warn", Level: LevelRed, Result: "recorded"}); err != nil {
		t.Fatal(err)
	}
	// A row outside the window is not counted.
	if err := telemetry.AppendEvent(historyHeartbeat(now.Add(-48*time.Hour), 1)); err != nil {
		t.Fatal(err)
	}
	work := NewWorkEventStore(dir)
	work.Now = func() time.Time { return now }
	if err := work.AppendDurable(WorkEvent{
		SchemaVersion: WorkEventSchemaVersion, EventID: hex32(1), OperationID: hex32(2),
		Event: WorkEventCancelled, Class: WorkClassBuild, Weight: 1, Outcome: "wrapper_interrupt", Timestamp: now.Add(-10 * time.Minute),
	}); err != nil {
		t.Fatal(err)
	}

	since, until := now.Add(-24*time.Hour), now.Add(5*time.Minute)
	clean := AuditTelemetrySQLite(dir, since, until)
	clean.Add(AuditWorkEventSQLite(dir, since, until))
	if clean.Rows != 3 || clean.ParseErrors+clean.ValidationErrors+clean.InsecureFiles != 0 || clean.Files < 2 {
		t.Fatalf("clean ledgers = %+v, want 3 rows and no faults", clean)
	}

	// Damage telemetry.sqlite the ways the audit must catch: a payload that
	// is not JSON, an event column that disagrees with its payload, an
	// action the reader would reject, and a mode other users can read.
	db, err := openTelemetrySQLite(filepath.Join(dir, telemetrySQLiteFile), false, false)
	if err != nil {
		t.Fatal(err)
	}
	ts := now.Add(-20 * time.Minute)
	for _, statement := range []struct {
		query string
		args  []any
	}{
		{`INSERT INTO telemetry_events (day_key, ts_ns, event, payload, payload_bytes) VALUES ('x', ?, 'heartbeat', '{not json', 1)`, []any{ts.UnixNano()}},
		{`INSERT INTO telemetry_events (day_key, ts_ns, event, payload, payload_bytes) VALUES ('x', ?, 'resident_started', ?, 1)`, []any{ts.UnixNano(), `{"timestamp":"` + ts.Format(time.RFC3339Nano) + `","event":"heartbeat"}`}},
		{`INSERT INTO telemetry_actions (day_key, ts_ns, payload, payload_bytes) VALUES ('x', ?, ?, 1)`, []any{ts.UnixNano(), `{"timestamp":"` + ts.Format(time.RFC3339Nano) + `"}`}},
	} {
		if _, err := db.Exec(statement.query, statement.args...); err != nil {
			t.Fatal(err)
		}
	}
	_ = db.Close()
	if err := os.Chmod(filepath.Join(dir, telemetrySQLiteFile), 0o644); err != nil {
		t.Fatal(err)
	}
	damaged := AuditTelemetrySQLite(dir, since, until)
	if damaged.Rows != 5 || damaged.ParseErrors != 1 || damaged.ValidationErrors != 2 || damaged.InsecureFiles != 1 {
		t.Fatalf("damaged telemetry ledger = %+v, want rows=5 parse=1 validation=2 insecure=1", damaged)
	}

	if missing := AuditTelemetrySQLite(t.TempDir(), since, until); missing != (SQLiteLedgerIntegrity{}) {
		t.Fatalf("missing ledger = %+v, want empty", missing)
	}
}
