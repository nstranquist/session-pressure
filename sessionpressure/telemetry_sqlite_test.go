package sessionpressure

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestTelemetryStoreSQLitePrimaryAndLegacyMerge(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2026, 7, 25, 12, 0, 0, 0, time.UTC)
	store := NewTelemetryStore(dir)
	store.Now = func() time.Time { return now }

	legacyEvent := TelemetryEvent{SchemaVersion: SchemaVersion, Timestamp: now.Add(-2 * time.Minute), Event: "resident_started"}
	legacyBody, err := json.Marshal(legacyEvent)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(store.dayPath(legacyEvent.Timestamp), append(legacyBody, '\n'), 0o600); err != nil {
		t.Fatal(err)
	}

	swapTransition := SwapThrashTransition{
		State: SwapThrashEntered,
		Cause: SwapThrashCauseExternal,
		Since: now.Add(-time.Minute),
	}
	if err := store.AppendEvent(TelemetryEvent{
		Timestamp:  now.Add(-time.Minute),
		Event:      SwapThrashTransitionEvent,
		SwapThrash: &swapTransition,
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.AppendActionDurable(Action{
		Timestamp: now,
		Kind:      "warn",
		Level:     LevelCritical,
		Result:    "recorded",
	}); err != nil {
		t.Fatal(err)
	}

	events, err := store.ReadEvents(10, now.Add(-10*time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	if len(events) != 2 || events[0].Event != "resident_started" || events[1].Event != SwapThrashTransitionEvent {
		t.Fatalf("merged events = %+v", events)
	}

	episodes, err := ReadSwapThrashEpisodes(dir, now.Add(-10*time.Minute), now)
	if err != nil {
		t.Fatal(err)
	}
	if episodes.Count != 1 {
		t.Fatalf("swap thrash episodes from sqlite = %+v, want count=1", episodes)
	}

	actions, err := store.ReadActions(10, now.Add(-10*time.Minute))
	if err != nil || len(actions) != 1 || actions[0].Kind != "warn" {
		t.Fatalf("sqlite actions = %+v err=%v", actions, err)
	}
}

func TestWorkControlEventsSQLitePrimaryAndReaders(t *testing.T) {
	dir := t.TempDir()
	now := time.Now().UTC()

	recordControlEvent(dir, map[string]any{
		"event":                "remote_work_finished",
		"duration_ms":          int64(420),
		"failed":               false,
		"placement_key":        "exact-key-1",
		"placement_family_key": "family-key-1",
	})
	recordControlEvent(dir, map[string]any{
		"event":  "work_local_placement",
		"reason": "mac_idle",
	})

	if _, err := os.Stat(filepath.Join(dir, "work-control-events.jsonl")); !os.IsNotExist(err) {
		t.Fatalf("expected zero legacy work-control-events.jsonl writes, stat err=%v", err)
	}
	if info, err := os.Stat(workControlEventsSQLitePath(dir)); err != nil {
		t.Fatal(err)
	} else if info.Mode().Perm() != 0o600 {
		t.Fatalf("work-control-events.sqlite mode = %o", info.Mode().Perm())
	}

	rows := readControlRows(dir, now.Add(-time.Minute), "remote_work_finished", "work_local_placement")
	if len(rows) != 2 {
		t.Fatalf("readControlRows count = %d, want 2", len(rows))
	}
	exact, family := readRemoteDurations(dir, PlacementKeys{Exact: "exact-key-1", Family: "family-key-1"}, now.Add(-time.Minute))
	if len(exact) != 1 || exact[0] != 420 || len(family) != 1 || family[0] != 420 {
		t.Fatalf("readRemoteDurations exact=%v family=%v", exact, family)
	}
}
