// Command swap-lag-history replays resident telemetry to back the swap lag
// release thresholds (Thresholds.SwapLagReleaseMinutes) with evidence.
//
// It reads every telemetry history source in the session-pressure data
// directory (telemetry.sqlite, snapshots-*.jsonl day files and their
// snapshots-*.jsonl*.gz archives, deduped on timestamp and event) and
// reports:
//   - the history span, the heartbeats that carried swap_lag_released, and
//     the swap high-water mark over all history and over the last 7 days;
//   - every red or critical record whose primary reason is the sticky swap
//     rung, with the swap-thrash latch state at that moment;
//   - the calm gaps between thrash episodes at swap >= the red line;
//   - for each candidate window W, how many calm gaps a W-minute release
//     would have released, the minutes released, and how many relapsed into
//     thrash within 10 minutes of the release.
//
// Usage: go run ./scripts/swap-lag-history [-dir DIR] [-red-mb 8192]
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"time"

	"github.com/nstranquist/session-pressure/sessionpressure"
)

type event struct {
	Event    string `json:"event"`
	Snapshot *struct {
		Level       string   `json:"level"`
		Reasons     []string `json:"reasons"`
		FreePercent int      `json:"free_percent"`
		SwapUsedMB  float64  `json:"swap_used_mb"`
	} `json:"snapshot"`
	Summary *struct {
		Level           string  `json:"level"`
		PrimaryReason   string  `json:"primary_reason"`
		FreePercent     int     `json:"free_percent"`
		SwapUsedMB      float64 `json:"swap_used_mb"`
		SwapLagReleased bool    `json:"swap_lag_released"`
	} `json:"summary"`
	SwapThrash *struct {
		State      string  `json:"state"`
		SwapUsedMB float64 `json:"swap_used_mb"`
	} `json:"swap_thrash"`
}

type levelRecord struct {
	at       time.Time
	level    string
	reason   string
	free     int
	swapMB   float64
	released bool
}

type thrashRecord struct {
	at     time.Time
	state  string
	swapMB float64
}

var swapRungReason = regexp.MustCompile(`^swap [0-9]+ MB >= (red|critical) `)

func main() {
	home, _ := os.UserHomeDir()
	dir := flag.String("dir", filepath.Join(home, ".nicos-dev", "session-pressure"), "session-pressure data directory")
	redMB := flag.Float64("red-mb", 8192, "swap red line in MB")
	flag.Parse()
	levels, thrash, err := load(*dir)
	if err != nil {
		fmt.Fprintln(os.Stderr, "swap-lag-history:", err)
		os.Exit(1)
	}
	report(os.Stdout, levels, thrash, *redMB, time.Now())
}

func load(dir string) ([]levelRecord, []thrashRecord, error) {
	history, err := sessionpressure.ReadTelemetryHistory(dir, time.Time{})
	if err != nil {
		return nil, nil, err
	}
	if len(history) == 0 {
		return nil, nil, fmt.Errorf("no telemetry history in %s", dir)
	}
	var levels []levelRecord
	var thrash []thrashRecord
	for _, entry := range history {
		var row event
		if json.Unmarshal(entry.Payload, &row) != nil {
			continue
		}
		switch {
		case row.Event == sessionpressure.SwapThrashTransitionEvent && row.SwapThrash != nil:
			thrash = append(thrash, thrashRecord{at: entry.Timestamp, state: row.SwapThrash.State, swapMB: row.SwapThrash.SwapUsedMB})
		case row.Snapshot != nil:
			reason := ""
			if len(row.Snapshot.Reasons) > 0 {
				reason = row.Snapshot.Reasons[0]
			}
			levels = append(levels, levelRecord{at: entry.Timestamp, level: row.Snapshot.Level, reason: reason, free: row.Snapshot.FreePercent, swapMB: row.Snapshot.SwapUsedMB})
		case row.Summary != nil:
			levels = append(levels, levelRecord{at: entry.Timestamp, level: row.Summary.Level, reason: row.Summary.PrimaryReason, free: row.Summary.FreePercent, swapMB: row.Summary.SwapUsedMB, released: row.Summary.SwapLagReleased})
		}
	}
	// History rows arrive in timestamp order, so both slices are sorted.
	return levels, thrash, nil
}

// latchAt reports the latch state at t and how long it has held.
func latchAt(thrash []thrashRecord, t time.Time) (string, time.Duration, bool) {
	var last *thrashRecord
	for index := range thrash {
		if thrash[index].at.After(t) {
			break
		}
		last = &thrash[index]
	}
	if last == nil {
		return "calm", 0, false
	}
	if last.state == "released" {
		return "calm", t.Sub(last.at), true
	}
	return "latched", t.Sub(last.at), true
}

type gap struct {
	length time.Duration
	swapMB float64
}

// calmGaps are the intervals from a release to the next entry.
func calmGaps(thrash []thrashRecord) []gap {
	var gaps []gap
	var released *thrashRecord
	for index := range thrash {
		row := &thrash[index]
		switch row.state {
		case "released":
			released = row
		case "entered":
			if released != nil {
				gaps = append(gaps, gap{length: row.at.Sub(released.at), swapMB: released.swapMB})
				released = nil
			}
		}
	}
	return gaps
}

func report(out io.Writer, levels []levelRecord, thrash []thrashRecord, redMB float64, now time.Time) {
	fmt.Fprintf(out, "records: %d level, %d thrash transitions\n", len(levels), len(thrash))
	released, peak, weekPeak := 0, levelRecord{}, levelRecord{}
	weekStart := now.Add(-7 * 24 * time.Hour)
	for _, record := range levels {
		if record.released {
			released++
		}
		if record.swapMB > peak.swapMB {
			peak = record
		}
		if !record.at.Before(weekStart) && record.swapMB > weekPeak.swapMB {
			weekPeak = record
		}
	}
	if len(levels) > 0 {
		fmt.Fprintf(out, "level span: %s to %s\n", levels[0].at.UTC().Format(time.RFC3339), levels[len(levels)-1].at.UTC().Format(time.RFC3339))
	}
	fmt.Fprintf(out, "swap_lag_released heartbeats: %d\n", released)
	for _, line := range []struct {
		label  string
		record levelRecord
	}{{"swap high-water mark", peak}, {"swap max last 7 days", weekPeak}} {
		if line.record.swapMB > 0 {
			fmt.Fprintf(out, "%s: %.0f MB at %s\n", line.label, line.record.swapMB, line.record.at.UTC().Format(time.RFC3339))
		} else {
			fmt.Fprintf(out, "%s: 0 MB\n", line.label)
		}
	}
	fmt.Fprintln(out)
	fmt.Fprintln(out, "sticky swap rung red/critical records (primary reason):")
	latched, calmMax := 0, time.Duration(0)
	count := 0
	for _, record := range levels {
		if record.level != "red" && record.level != "critical" || !swapRungReason.MatchString(record.reason) {
			continue
		}
		count++
		state, held, known := latchAt(thrash, record.at)
		if state == "latched" {
			latched++
		} else if known && held > calmMax {
			calmMax = held
		}
		fmt.Fprintf(out, "  %s %-8s free=%d%% swap=%.0f MB thrash=%s for %s\n", record.at.UTC().Format("01-02T15:04:05"), record.level, record.free, record.swapMB, state, held.Round(time.Second))
	}
	fmt.Fprintf(out, "  total=%d latched=%d longest_calm=%s\n\n", count, latched, calmMax.Round(time.Second))

	gaps := calmGaps(thrash)
	var high []time.Duration
	for _, g := range gaps {
		if g.swapMB >= redMB {
			high = append(high, g.length)
		}
	}
	sort.Slice(high, func(i, j int) bool { return high[i] < high[j] })
	fmt.Fprintf(out, "calm gaps between thrash episodes at swap >= %.0f MB: n=%d", redMB, len(high))
	if len(high) > 0 {
		pct := func(p float64) time.Duration { return high[min(len(high)-1, int(float64(len(high))*p))] }
		fmt.Fprintf(out, " p25=%s p50=%s p75=%s p90=%s p95=%s max=%s", pct(.25), pct(.5), pct(.75), pct(.9), pct(.95), high[len(high)-1])
	}
	fmt.Fprintln(out)
	fmt.Fprintln(out, "\nwindow  released_gaps  released_minutes  relapse_within_10m")
	for _, minutes := range []int{5, 10, 15, 20, 30} {
		window := time.Duration(minutes) * time.Minute
		released, relapse := 0, 0
		var minutesReleased float64
		for _, length := range high {
			if length < window {
				continue
			}
			released++
			minutesReleased += (length - window).Minutes()
			if length < window+10*time.Minute {
				relapse++
			}
		}
		fmt.Fprintf(out, "%4dm  %13d  %16.0f  %18d\n", minutes, released, minutesReleased, relapse)
	}
}
