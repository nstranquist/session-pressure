package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/nstranquist/session-pressure/internal/jsonl"
	"github.com/nstranquist/session-pressure/sessionpressure"
)

func writeDayFile(t *testing.T, dir string, day time.Time, events ...sessionpressure.TelemetryEvent) string {
	t.Helper()
	var body []byte
	for _, event := range events {
		event.SchemaVersion = sessionpressure.SchemaVersion
		line, err := json.Marshal(event)
		if err != nil {
			t.Fatal(err)
		}
		body = append(append(body, line...), '\n')
	}
	path := filepath.Join(dir, "snapshots-"+day.Local().Format("20060102")+".jsonl")
	if err := os.WriteFile(path, body, 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func heartbeat(at time.Time, level sessionpressure.Level, reason string, swapMB float64) sessionpressure.TelemetryEvent {
	return sessionpressure.TelemetryEvent{Timestamp: at, Event: "heartbeat", Summary: &sessionpressure.TelemetrySnapshotSummary{
		Timestamp: at, Level: level, PrimaryReason: reason, FreePercent: 20, SwapUsedMB: swapMB,
	}}
}

func thrash(at time.Time, state string, swapMB float64) sessionpressure.TelemetryEvent {
	return sessionpressure.TelemetryEvent{Timestamp: at, Event: sessionpressure.SwapThrashTransitionEvent, SwapThrash: &sessionpressure.SwapThrashTransition{
		State: state, SwapUsedMB: swapMB,
	}}
}

// TestLoadMergesArchiveDayFileAndSQLite builds one thrash cycle spread over
// the three places history lives: the entry in a gzip archive, the release
// in a legacy day file, and the next entry in telemetry.sqlite. One
// heartbeat is in both the day file and SQLite and must count once.
func TestLoadMergesArchiveDayFileAndSQLite(t *testing.T) {
	dir := t.TempDir()
	at := func(day, hour, minute int) time.Time { return time.Date(2026, 11, day, hour, minute, 0, 0, time.Local) }
	const rung = "swap 13000 MB >= red 12288 MB"

	archived, err := jsonl.ArchiveFile(writeDayFile(t, dir, at(18, 10, 0),
		heartbeat(at(18, 10, 10), sessionpressure.LevelRed, rung, 13000),
		thrash(at(18, 10, 5), sessionpressure.SwapThrashEntered, 13100),
	))
	if err != nil || !strings.HasSuffix(archived, ".jsonl.gz") {
		t.Fatalf("archive = %q err=%v", archived, err)
	}
	overlap := heartbeat(at(25, 9, 0), sessionpressure.LevelRed, rung, 13300)
	writeDayFile(t, dir, at(25, 9, 0),
		thrash(at(25, 8, 0), sessionpressure.SwapThrashReleased, 13200),
		overlap,
	)
	released := heartbeat(at(25, 9, 30), sessionpressure.LevelNormal, "", 4000)
	released.Summary.SwapLagReleased = true
	store := sessionpressure.NewTelemetryStore(dir)
	for _, event := range []sessionpressure.TelemetryEvent{
		overlap,
		released,
		thrash(at(25, 9, 40), sessionpressure.SwapThrashEntered, 13400),
	} {
		if err := store.AppendEvent(event); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := os.Stat(filepath.Join(dir, "telemetry.sqlite")); err != nil {
		t.Fatalf("fixture has no telemetry.sqlite: %v", err)
	}

	levels, transitions, err := load(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(levels) != 3 || len(transitions) != 3 {
		t.Fatalf("levels=%d transitions=%d, want 3 and 3 (overlap counted once)", len(levels), len(transitions))
	}
	if !levels[0].at.Equal(at(18, 10, 10)) || !levels[1].at.Equal(at(25, 9, 0)) || levels[2].level != "normal" {
		t.Fatalf("levels out of order: %+v", levels)
	}
	gaps := calmGaps(transitions)
	if len(gaps) != 1 || gaps[0].length != 100*time.Minute || gaps[0].swapMB != 13200 {
		t.Fatalf("calm gaps = %+v, want one 100m gap released at 13200 MB", gaps)
	}

	var out bytes.Buffer
	report(&out, levels, transitions, 12288, at(26, 0, 0))
	text := out.String()
	for _, want := range []string{
		"records: 3 level, 3 thrash transitions",
		"level span: " + at(18, 10, 10).UTC().Format(time.RFC3339) + " to " + at(25, 9, 30).UTC().Format(time.RFC3339),
		"swap_lag_released heartbeats: 1",
		"swap high-water mark: 13300 MB at " + at(25, 9, 0).UTC().Format(time.RFC3339),
		"swap max last 7 days: 13300 MB at " + at(25, 9, 0).UTC().Format(time.RFC3339),
		"total=2 latched=1 longest_calm=1h0m0s",
		"calm gaps between thrash episodes at swap >= 12288 MB: n=1",
	} {
		if !strings.Contains(text, want) {
			t.Fatalf("report lacks %q:\n%s", want, text)
		}
	}
}

func TestLoadReportsEmptyDirectory(t *testing.T) {
	if _, _, err := load(t.TempDir()); err == nil || !strings.Contains(err.Error(), "no telemetry history") {
		t.Fatalf("empty dir error = %v", err)
	}
}
