package sessionpressure

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/nstranquist/session-pressure/internal/jsonl"
)

// historyFixture writes telemetry history the way production leaves it:
// gzip archives made by the real archiver, a legacy JSONL day file, and
// telemetry.sqlite written by TelemetryStore.AppendEvent.
type historyFixture struct {
	t     *testing.T
	dir   string
	store *TelemetryStore
}

func newHistoryFixture(t *testing.T) historyFixture {
	t.Helper()
	dir := t.TempDir()
	return historyFixture{t: t, dir: dir, store: NewTelemetryStore(dir)}
}

func (fixture historyFixture) dayFile(day time.Time, events ...TelemetryEvent) string {
	fixture.t.Helper()
	var body []byte
	for _, event := range events {
		event.SchemaVersion = SchemaVersion
		line, err := json.Marshal(event)
		if err != nil {
			fixture.t.Fatal(err)
		}
		body = append(append(body, line...), '\n')
	}
	path := fixture.store.dayPath(day)
	if err := os.WriteFile(path, body, 0o600); err != nil {
		fixture.t.Fatal(err)
	}
	return path
}

func (fixture historyFixture) archive(day time.Time, events ...TelemetryEvent) string {
	fixture.t.Helper()
	archived, err := jsonl.ArchiveFile(fixture.dayFile(day, events...))
	if err != nil {
		fixture.t.Fatal(err)
	}
	return archived
}

func (fixture historyFixture) sqlite(events ...TelemetryEvent) {
	fixture.t.Helper()
	for _, event := range events {
		if err := fixture.store.AppendEvent(event); err != nil {
			fixture.t.Fatal(err)
		}
	}
}

func historyHeartbeat(at time.Time, swapMB float64) TelemetryEvent {
	return TelemetryEvent{Timestamp: at, Event: "heartbeat", Summary: &TelemetrySnapshotSummary{Timestamp: at, Level: LevelRed, SwapUsedMB: swapMB}}
}

func historyThrash(at time.Time, state string, swapMB float64) TelemetryEvent {
	return TelemetryEvent{Timestamp: at, Event: SwapThrashTransitionEvent, SwapThrash: &SwapThrashTransition{State: state, SwapUsedMB: swapMB}}
}

func historyEvents(rows []TelemetryHistoryRow) string {
	names := make([]string, 0, len(rows))
	for _, row := range rows {
		names = append(names, row.Timestamp.Local().Format("0102T15")+":"+row.Event)
	}
	return strings.Join(names, " ")
}

func TestReadTelemetryHistoryMergesArchivesDayFilesAndSQLite(t *testing.T) {
	fixture := newHistoryFixture(t)
	at := func(month time.Month, day, hour int) time.Time {
		return time.Date(2026, month, day, hour, 0, 0, 0, time.Local)
	}
	// 11-19 has two archives: the plain name, then the numbered name the
	// archiver picks when the plain one is taken.
	first := fixture.archive(at(11, 19, 9), historyHeartbeat(at(11, 19, 9), 9000))
	second := fixture.archive(at(11, 19, 10), historyHeartbeat(at(11, 19, 10), 9100))
	if filepath.Base(first) != "snapshots-20261119.jsonl.gz" || filepath.Base(second) != "snapshots-20261119.jsonl-1.gz" {
		t.Fatalf("archive names = %s, %s", filepath.Base(first), filepath.Base(second))
	}
	fixture.archive(at(11, 20, 12), historyThrash(at(11, 20, 12), SwapThrashEntered, 13000))
	// 12-01 is a legacy day file. A verified copy beside it holds the same
	// rows, and one row was also copied into SQLite: each must count once.
	// The writer recorded the 13:00 heartbeat twice, so both copies stay.
	overlap := historyHeartbeat(at(12, 1, 14), 12500)
	dayFile := fixture.dayFile(at(12, 1, 12),
		historyThrash(at(12, 1, 12), SwapThrashReleased, 12800),
		historyHeartbeat(at(12, 1, 13), 12600),
		historyHeartbeat(at(12, 1, 13), 12600),
		overlap,
	)
	if _, err := jsonl.ArchiveCopy(dayFile, at(12, 2, 0)); err != nil {
		t.Fatal(err)
	}
	fixture.sqlite(overlap, historyThrash(at(12, 7, 8), SwapThrashEntered, 14000), historyHeartbeat(at(12, 7, 9), 14100))

	rows, err := ReadTelemetryHistory(fixture.dir, time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	want := "1119T09:heartbeat 1119T10:heartbeat 1120T12:swap_thrash_transition 1201T12:swap_thrash_transition 1201T13:heartbeat 1201T13:heartbeat 1201T14:heartbeat 1207T08:swap_thrash_transition 1207T09:heartbeat"
	if got := historyEvents(rows); got != want {
		t.Fatalf("history\n got %s\nwant %s", got, want)
	}

	thrash, err := ReadTelemetryHistory(fixture.dir, time.Time{}, SwapThrashTransitionEvent)
	if err != nil {
		t.Fatal(err)
	}
	if got := historyEvents(thrash); got != "1120T12:swap_thrash_transition 1201T12:swap_thrash_transition 1207T08:swap_thrash_transition" {
		t.Fatalf("thrash history = %s", got)
	}

	events, err := fixture.store.ReadEvents(2, time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	if len(events) != 2 || events[0].Event != SwapThrashTransitionEvent || events[1].Event != "heartbeat" || events[1].Summary.SwapUsedMB != 14100 {
		t.Fatalf("ReadEvents tail = %+v", events)
	}

	// The latch entered in an archive and released in a day file is one
	// closed episode; the SQLite entry opens the next one.
	episodes, err := ReadSwapThrashEpisodes(fixture.dir, at(11, 20, 0), at(12, 7, 10))
	if err != nil {
		t.Fatal(err)
	}
	// Without the archive the release would close a zero-length episode;
	// without dedupe the copied release would count a third episode.
	firstEpisode := at(12, 1, 12).Sub(at(11, 20, 12)).Seconds()
	if episodes.Count != 2 || !episodes.Open || episodes.LongestSeconds != firstEpisode {
		t.Fatalf("episodes = %+v, want count=2 open longest=%v", episodes, firstEpisode)
	}
}

func TestReadTelemetryHistoryOpensOnlyDaysInWindow(t *testing.T) {
	fixture := newHistoryFixture(t)
	now := time.Date(2026, 12, 7, 12, 0, 0, 0, time.Local)
	// A corrupt archive older than the window must not be opened.
	old := filepath.Join(fixture.dir, "snapshots-"+now.AddDate(0, 0, -10).Format("20060102")+".jsonl.gz")
	if err := os.WriteFile(old, []byte("not gzip"), 0o600); err != nil {
		t.Fatal(err)
	}
	// Names that are not day files or archives are not history.
	for _, name := range []string{"snapshots-latest.jsonl", "snapshots-20261206.jsonl.tmp"} {
		if err := os.WriteFile(filepath.Join(fixture.dir, name), []byte("{}\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	fixture.archive(now.AddDate(0, 0, -1), historyHeartbeat(now.AddDate(0, 0, -1), 1), historyHeartbeat(now.Add(-90*time.Minute), 2))
	fixture.sqlite(historyHeartbeat(now.Add(-2*time.Hour), 3), historyHeartbeat(now.Add(-time.Minute), 4))

	rows, err := ReadTelemetryHistory(fixture.dir, now.Add(-3*time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 3 || !rows[0].Timestamp.Equal(now.Add(-2*time.Hour)) || !rows[2].Timestamp.Equal(now.Add(-time.Minute)) {
		t.Fatalf("window rows = %s", historyEvents(rows))
	}
	// Reading the whole history does open the corrupt archive and says so.
	if _, err := ReadTelemetryHistory(fixture.dir, time.Time{}); err == nil || !strings.Contains(err.Error(), filepath.Base(old)) {
		t.Fatalf("full read error = %v, want the corrupt archive named", err)
	}
}
