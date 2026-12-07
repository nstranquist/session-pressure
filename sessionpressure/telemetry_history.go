package sessionpressure

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"
)

// Telemetry event history lives in three places:
//
//   - telemetry.sqlite (table telemetry_events), the only place new rows go;
//   - snapshots-YYYYMMDD.jsonl day files written before the SQLite cutover;
//   - the gzip archives Prune moves aged day files into
//     (snapshots-YYYYMMDD.jsonl.gz, or snapshots-YYYYMMDD.jsonl-N.gz when
//     that name is taken).
//
// A day file can sit next to an archive of the same rows when an archive
// run kept its source, so a row can appear in more than one source.
// ReadTelemetryHistory is the one reader that sees all three.

const telemetryDayFilePrefix = "snapshots-"

// telemetryHistorySlack widens the day-file window. Day files are named by
// the writer's local date, and two days covers any time zone change.
const telemetryHistorySlack = 48 * time.Hour

// telemetryHistoryMaxLine bounds one JSONL row.
const telemetryHistoryMaxLine = 4 << 20

// TelemetryHistoryRow is one telemetry event row as it was written.
type TelemetryHistoryRow struct {
	Timestamp time.Time
	Event     string
	Payload   []byte
}

type telemetryHistoryKey struct {
	seconds int64
	nanos   int
	event   string
}

// telemetryHistoryCollector keeps the first copy of a row. A row that a
// different source already returned is skipped. Rows that repeat inside
// one source are kept, because the writer recorded them twice.
type telemetryHistoryCollector struct {
	since  time.Time
	events []string
	seen   map[telemetryHistoryKey]int
	rows   []TelemetryHistoryRow
}

func (collector *telemetryHistoryCollector) add(source int, at time.Time, event string, payload []byte) {
	if !collector.since.IsZero() && at.Before(collector.since) {
		return
	}
	if len(collector.events) > 0 && !slices.Contains(collector.events, event) {
		return
	}
	key := telemetryHistoryKey{seconds: at.Unix(), nanos: at.Nanosecond(), event: event}
	if first, ok := collector.seen[key]; ok && first != source {
		return
	}
	collector.seen[key] = source
	collector.rows = append(collector.rows, TelemetryHistoryRow{Timestamp: at, Event: event, Payload: payload})
}

// ReadTelemetryHistory returns the telemetry event rows in dir at or after
// since (all rows when since is zero) from every source: gzip archives,
// legacy JSONL day files and telemetry.sqlite. A row found in more than one
// source is returned once, keyed by (timestamp, event). When events is not
// empty, only rows with those event names are returned. Rows are sorted by
// timestamp; ties keep source order. Malformed rows are skipped. The SQLite
// store is opened read-only.
func ReadTelemetryHistory(dir string, since time.Time, events ...string) ([]TelemetryHistoryRow, error) {
	collector := &telemetryHistoryCollector{since: since, events: events, seen: map[telemetryHistoryKey]int{}}
	files, err := telemetryDayFiles(dir, since)
	if err != nil {
		return nil, err
	}
	for index, path := range files {
		if err := readTelemetryDayFile(path, index, collector); err != nil {
			return nil, err
		}
	}
	if err := readTelemetryHistorySQLite(filepath.Join(dir, telemetrySQLiteFile), len(files), collector); err != nil {
		return nil, err
	}
	sort.SliceStable(collector.rows, func(i, j int) bool {
		return collector.rows[i].Timestamp.Before(collector.rows[j].Timestamp)
	})
	return collector.rows, nil
}

// telemetryDayFiles lists the day files and archives whose day can hold
// rows at or after since, in name order.
func telemetryDayFiles(dir string, since time.Time) ([]string, error) {
	matches, err := filepath.Glob(filepath.Join(dir, telemetryDayFilePrefix+"*"))
	if err != nil {
		return nil, err
	}
	cutoff := ""
	if !since.IsZero() {
		cutoff = since.Local().Add(-telemetryHistorySlack).Format("20060102")
	}
	files := make([]string, 0, len(matches))
	for _, path := range matches {
		day, _, ok := parseTelemetryDayFile(filepath.Base(path))
		if !ok || (cutoff != "" && day < cutoff) {
			continue
		}
		files = append(files, path)
	}
	sort.Strings(files)
	return files, nil
}

// parseTelemetryDayFile returns the YYYYMMDD day of a day file or archive
// name and whether it is gzip. Other names are not history.
func parseTelemetryDayFile(base string) (day string, gzipped bool, ok bool) {
	rest, found := strings.CutPrefix(base, telemetryDayFilePrefix)
	if !found || len(rest) < len("20060102") {
		return "", false, false
	}
	day, suffix := rest[:len("20060102")], rest[len("20060102"):]
	if _, err := time.Parse("20060102", day); err != nil {
		return "", false, false
	}
	switch {
	case suffix == ".jsonl":
		return day, false, true
	case strings.HasPrefix(suffix, ".jsonl") && strings.HasSuffix(suffix, ".gz"):
		return day, true, true
	default:
		return "", false, false
	}
}

func readTelemetryDayFile(path string, source int, collector *telemetryHistoryCollector) error {
	base := filepath.Base(path)
	_, gzipped, _ := parseTelemetryDayFile(base)
	file, err := os.Open(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil // Prune archived it after the listing.
		}
		return err
	}
	defer file.Close()
	var reader io.Reader = file
	if gzipped {
		archive, err := gzip.NewReader(file)
		if err != nil {
			return fmt.Errorf("read %s: %w", base, err)
		}
		defer archive.Close()
		reader = archive
	}
	markers := make([][]byte, 0, len(collector.events))
	for _, event := range collector.events {
		markers = append(markers, []byte(`"event":"`+event+`"`))
	}
	scanner := bufio.NewScanner(reader)
	scanner.Buffer(make([]byte, 0, 64<<10), telemetryHistoryMaxLine)
	for scanner.Scan() {
		line := scanner.Bytes()
		if len(markers) > 0 && !slices.ContainsFunc(markers, func(marker []byte) bool { return bytes.Contains(line, marker) }) {
			continue
		}
		var header struct {
			Timestamp time.Time `json:"timestamp"`
			Event     string    `json:"event"`
		}
		if json.Unmarshal(line, &header) != nil {
			continue
		}
		collector.add(source, header.Timestamp, header.Event, bytes.Clone(line))
	}
	if err := scanner.Err(); err != nil {
		return fmt.Errorf("read %s: %w", base, err)
	}
	return nil
}

func readTelemetryHistorySQLite(path string, source int, collector *telemetryHistoryCollector) error {
	if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
		return nil
	} else if err != nil {
		return err
	}
	db, err := openTelemetrySQLite(path, true, false)
	if err != nil {
		return err
	}
	defer db.Close()
	query := `SELECT ts_ns, event, payload FROM telemetry_events`
	var where []string
	var args []any
	if len(collector.events) > 0 {
		where = append(where, `event IN (?`+strings.Repeat(`, ?`, len(collector.events)-1)+`)`)
		for _, event := range collector.events {
			args = append(args, event)
		}
	}
	if !collector.since.IsZero() {
		where = append(where, `ts_ns >= ?`)
		args = append(args, collector.since.UTC().UnixNano())
	}
	if len(where) > 0 {
		query += ` WHERE ` + strings.Join(where, ` AND `)
	}
	query += ` ORDER BY ts_ns ASC, id ASC`
	var rows *sql.Rows
	rows, err = db.Query(query, args...)
	if err != nil {
		if strings.Contains(err.Error(), "no such table") {
			return nil
		}
		return fmt.Errorf("query %s: %w", telemetrySQLiteFile, err)
	}
	defer rows.Close()
	for rows.Next() {
		var tsNS int64
		var event, payload string
		if err := rows.Scan(&tsNS, &event, &payload); err != nil {
			return fmt.Errorf("scan %s: %w", telemetrySQLiteFile, err)
		}
		collector.add(source, time.Unix(0, tsNS).UTC(), event, []byte(payload))
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("iterate %s: %w", telemetrySQLiteFile, err)
	}
	return nil
}
