package sessionpressure

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/nstranquist/session-pressure/internal/spdb"
)

const telemetrySQLiteFile = "telemetry.sqlite"

func (store *TelemetryStore) sqlitePath() string {
	return filepath.Join(store.Dir, telemetrySQLiteFile)
}

func openTelemetrySQLite(path string, readOnly bool, durable bool) (*sql.DB, error) {
	if !readOnly {
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			return nil, err
		}
	}
	query := url.Values{}
	query.Add("_pragma", "busy_timeout(5000)")
	if readOnly {
		query.Set("mode", "ro")
	} else {
		query.Add("_pragma", "journal_mode(WAL)")
		if durable {
			query.Add("_pragma", "synchronous(FULL)")
		} else {
			query.Add("_pragma", "synchronous(NORMAL)")
		}
	}
	db, err := spdb.Open((&url.URL{Scheme: "file", Path: path, RawQuery: query.Encode()}).String())
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	if !readOnly {
		if _, err := db.Exec(`
			CREATE TABLE IF NOT EXISTS telemetry_events (
				id INTEGER PRIMARY KEY AUTOINCREMENT,
				day_key TEXT NOT NULL,
				ts_ns INTEGER NOT NULL,
				event TEXT NOT NULL,
				payload TEXT NOT NULL,
				payload_bytes INTEGER NOT NULL
			);
			CREATE INDEX IF NOT EXISTS idx_telemetry_events_ts ON telemetry_events(ts_ns);
			CREATE INDEX IF NOT EXISTS idx_telemetry_events_day ON telemetry_events(day_key);
			CREATE INDEX IF NOT EXISTS idx_telemetry_events_event_ts ON telemetry_events(event, ts_ns);
			CREATE TABLE IF NOT EXISTS telemetry_actions (
				id INTEGER PRIMARY KEY AUTOINCREMENT,
				day_key TEXT NOT NULL,
				ts_ns INTEGER NOT NULL,
				payload TEXT NOT NULL,
				payload_bytes INTEGER NOT NULL
			);
			CREATE INDEX IF NOT EXISTS idx_telemetry_actions_ts ON telemetry_actions(ts_ns);
			CREATE INDEX IF NOT EXISTS idx_telemetry_actions_day ON telemetry_actions(day_key);
		`); err != nil {
			_ = db.Close()
			return nil, err
		}
		_ = os.Chmod(path, 0o600)
	}
	return db, nil
}

func (store *TelemetryStore) appendEventSQLite(event TelemetryEvent, body []byte) error {
	db, err := openTelemetrySQLite(store.sqlitePath(), false, false)
	if err != nil {
		return err
	}
	defer db.Close()
	dayKey := event.Timestamp.Local().Format("20060102")
	_, err = db.Exec(
		`INSERT INTO telemetry_events (day_key, ts_ns, event, payload, payload_bytes) VALUES (?, ?, ?, ?, ?)`,
		dayKey, event.Timestamp.UTC().UnixNano(), event.Event, string(body), len(body)+1,
	)
	return err
}

func (store *TelemetryStore) appendActionSQLite(action Action, body []byte, durable bool) error {
	db, err := openTelemetrySQLite(store.sqlitePath(), false, durable)
	if err != nil {
		return err
	}
	defer db.Close()
	dayKey := action.Timestamp.Local().Format("20060102")
	_, err = db.Exec(
		`INSERT INTO telemetry_actions (day_key, ts_ns, payload, payload_bytes) VALUES (?, ?, ?, ?)`,
		dayKey, action.Timestamp.UTC().UnixNano(), string(body), len(body)+1,
	)
	return err
}

func (store *TelemetryStore) sqliteBytesForDay(dayKey string) int64 {
	path := store.sqlitePath()
	if _, err := os.Stat(path); err != nil {
		return 0
	}
	db, err := openTelemetrySQLite(path, true, false)
	if err != nil {
		return 0
	}
	defer db.Close()
	var total int64
	var part int64
	if err := db.QueryRow(`SELECT COALESCE(SUM(payload_bytes), 0) FROM telemetry_events WHERE day_key = ?`, dayKey).Scan(&part); err == nil {
		total += part
	}
	part = 0
	if err := db.QueryRow(`SELECT COALESCE(SUM(payload_bytes), 0) FROM telemetry_actions WHERE day_key = ?`, dayKey).Scan(&part); err == nil {
		total += part
	}
	return total
}

func (store *TelemetryStore) readEventsSQLite(since time.Time) ([]TelemetryEvent, error) {
	path := store.sqlitePath()
	if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
		return nil, nil
	} else if err != nil {
		return nil, err
	}
	db, err := openTelemetrySQLite(path, true, false)
	if err != nil {
		return nil, err
	}
	defer db.Close()
	var sqlRows *sql.Rows
	if since.IsZero() {
		sqlRows, err = db.Query(`SELECT payload FROM telemetry_events ORDER BY ts_ns ASC, id ASC`)
	} else {
		sqlRows, err = db.Query(`SELECT payload FROM telemetry_events WHERE ts_ns >= ? ORDER BY ts_ns ASC, id ASC`, since.UTC().UnixNano())
	}
	if err != nil {
		if strings.Contains(err.Error(), "no such table") {
			return nil, nil
		}
		return nil, err
	}
	defer sqlRows.Close()
	var events []TelemetryEvent
	for sqlRows.Next() {
		var raw string
		if scanErr := sqlRows.Scan(&raw); scanErr != nil {
			return nil, scanErr
		}
		var event TelemetryEvent
		if json.Unmarshal([]byte(raw), &event) != nil {
			continue
		}
		if !since.IsZero() && event.Timestamp.Before(since) {
			continue
		}
		events = append(events, event)
	}
	return events, sqlRows.Err()
}

func (store *TelemetryStore) readEventPayloadsSQLite(dayKey string) ([][]byte, error) {
	path := store.sqlitePath()
	if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
		return nil, nil
	} else if err != nil {
		return nil, err
	}
	db, err := openTelemetrySQLite(path, true, false)
	if err != nil {
		return nil, err
	}
	defer db.Close()
	sqlRows, err := db.Query(`SELECT payload FROM telemetry_events WHERE day_key = ? ORDER BY id ASC`, dayKey)
	if err != nil {
		return nil, err
	}
	defer sqlRows.Close()
	var out [][]byte
	for sqlRows.Next() {
		var raw string
		if scanErr := sqlRows.Scan(&raw); scanErr != nil {
			return nil, scanErr
		}
		out = append(out, []byte(raw))
	}
	return out, sqlRows.Err()
}

func (store *TelemetryStore) readActionsSQLite(since time.Time) ([]Action, error) {
	path := store.sqlitePath()
	if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
		return nil, nil
	} else if err != nil {
		return nil, err
	}
	db, err := openTelemetrySQLite(path, true, false)
	if err != nil {
		return nil, err
	}
	defer db.Close()
	var sqlRows *sql.Rows
	if since.IsZero() {
		sqlRows, err = db.Query(`SELECT id, payload FROM telemetry_actions ORDER BY ts_ns ASC, id ASC`)
	} else {
		sqlRows, err = db.Query(`SELECT id, payload FROM telemetry_actions WHERE ts_ns >= ? ORDER BY ts_ns ASC, id ASC`, since.UTC().UnixNano())
	}
	if err != nil {
		if strings.Contains(err.Error(), "no such table") {
			return nil, nil
		}
		return nil, fmt.Errorf("query action ledger %s: %w", telemetrySQLiteFile, err)
	}
	defer sqlRows.Close()
	var actions []Action
	for sqlRows.Next() {
		var id int64
		var raw string
		if scanErr := sqlRows.Scan(&id, &raw); scanErr != nil {
			return nil, fmt.Errorf("scan action ledger %s: %w", telemetrySQLiteFile, scanErr)
		}
		var action Action
		if decodeErr := json.Unmarshal([]byte(raw), &action); decodeErr != nil {
			return nil, fmt.Errorf("decode action ledger %s row %d: %w", telemetrySQLiteFile, id, decodeErr)
		}
		if action.SchemaVersion != SchemaVersion || action.Timestamp.IsZero() || strings.TrimSpace(action.Kind) == "" || strings.TrimSpace(action.Result) == "" {
			return nil, fmt.Errorf("invalid action ledger %s row %d", telemetrySQLiteFile, id)
		}
		if since.IsZero() || !action.Timestamp.Before(since) {
			actions = append(actions, action)
		}
	}
	if err := sqlRows.Err(); err != nil {
		return nil, fmt.Errorf("iterate action ledger %s: %w", telemetrySQLiteFile, err)
	}
	return actions, nil
}

func readSwapThrashEventsSQLite(dir string, since time.Time) ([]swapThrashHistoryEvent, error) {
	path := filepath.Join(dir, telemetrySQLiteFile)
	if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
		return nil, nil
	} else if err != nil {
		return nil, err
	}
	db, err := openTelemetrySQLite(path, true, false)
	if err != nil {
		return nil, err
	}
	defer db.Close()
	var sqlRows *sql.Rows
	if since.IsZero() {
		sqlRows, err = db.Query(
			`SELECT payload FROM telemetry_events WHERE event IN (?, ?, ?) ORDER BY ts_ns ASC, id ASC`,
			SwapThrashTransitionEvent, "resident_started", "resident_stopped",
		)
	} else {
		sqlRows, err = db.Query(
			`SELECT payload FROM telemetry_events WHERE event IN (?, ?, ?) AND ts_ns >= ? ORDER BY ts_ns ASC, id ASC`,
			SwapThrashTransitionEvent, "resident_started", "resident_stopped", since.UTC().UnixNano(),
		)
	}
	if err != nil {
		if strings.Contains(err.Error(), "no such table") {
			return nil, nil
		}
		return nil, err
	}
	defer sqlRows.Close()
	var out []swapThrashHistoryEvent
	for sqlRows.Next() {
		var raw string
		if scanErr := sqlRows.Scan(&raw); scanErr != nil {
			return nil, scanErr
		}
		var row swapThrashHistoryEvent
		if json.Unmarshal([]byte(raw), &row) != nil {
			continue
		}
		if !since.IsZero() && row.Timestamp.Before(since) {
			continue
		}
		out = append(out, row)
	}
	return out, sqlRows.Err()
}
