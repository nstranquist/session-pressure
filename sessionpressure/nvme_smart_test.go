package sessionpressure

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestPersistNVMeSMARTDedupesUnchangedWear(t *testing.T) {
	dir := t.TempDir()
	snapshot := NVMeSMARTSnapshot{
		SchemaVersion:    nvmeSMARTSnapshotSchemaVersion,
		CapturedAt:       time.Date(2026, 8, 27, 18, 0, 0, 0, time.UTC),
		Source:           "test",
		Available:        true,
		Model:            "APPLE SSD AP1024R",
		Serial:           "test-serial",
		PercentageUsed:   10,
		DataUnitsWritten: 460343686,
		HostBytesWritten: dataUnitsToBytes(460343686),
	}
	appended, err := PersistNVMeSMART(dir, snapshot)
	if err != nil || !appended {
		t.Fatalf("first persist appended=%v err=%v", appended, err)
	}
	snapshot.CapturedAt = snapshot.CapturedAt.Add(time.Hour)
	appended, err = PersistNVMeSMART(dir, snapshot)
	if err != nil || appended {
		t.Fatalf("unchanged wear should not append jsonl: appended=%v err=%v", appended, err)
	}
	snapshot.DataUnitsWritten++
	snapshot.HostBytesWritten = dataUnitsToBytes(snapshot.DataUnitsWritten)
	snapshot.CapturedAt = snapshot.CapturedAt.Add(time.Hour)
	appended, err = PersistNVMeSMART(dir, snapshot)
	if err != nil || !appended {
		t.Fatalf("moved wear should append: appended=%v err=%v", appended, err)
	}
	if _, err := os.Stat(nvmeSMARTHistoryPath(dir)); !os.IsNotExist(err) {
		t.Fatalf("expected zero legacy nvme jsonl writes, stat err=%v", err)
	}
	if info, err := os.Stat(nvmeSMARTHistorySQLitePath(dir)); err != nil {
		t.Fatal(err)
	} else if info.Mode().Perm() != 0o600 {
		t.Fatalf("nvme sqlite mode = %o", info.Mode().Perm())
	}
	rows, err := readNVMeSMARTHistorySQLite(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 2 {
		t.Fatalf("history rows=%d want 2", len(rows))
	}
	latest, err := os.ReadFile(nvmeSMARTLatestPath(dir))
	if err != nil {
		t.Fatal(err)
	}
	var latestSnapshot NVMeSMARTSnapshot
	if err := json.Unmarshal(latest, &latestSnapshot); err != nil {
		t.Fatal(err)
	}
	if latestSnapshot.DataUnitsWritten != snapshot.DataUnitsWritten {
		t.Fatalf("latest=%d want %d", latestSnapshot.DataUnitsWritten, snapshot.DataUnitsWritten)
	}
	if _, err := os.Stat(filepath.Join(dir, nvmeSMARTLatestFile)); err != nil {
		t.Fatal(err)
	}
}

func TestDataUnitsToBytesUsesNVMeSpec(t *testing.T) {
	if got := dataUnitsToBytes(2); got != 1_024_000 {
		t.Fatalf("dataUnitsToBytes(2)=%d want 1024000", got)
	}
}
