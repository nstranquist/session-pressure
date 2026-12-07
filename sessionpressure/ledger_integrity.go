package sessionpressure

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// SQLiteLedgerIntegrity is an audit count over one or more SQLite ledgers:
// the database files seen, the rows in the window, rows whose payload is not
// JSON (ParseErrors) or is JSON the owner would reject (ValidationErrors),
// and database files that are not private regular files.
type SQLiteLedgerIntegrity struct {
	Files            int `json:"files"`
	Rows             int `json:"rows"`
	ParseErrors      int `json:"parse_errors"`
	ValidationErrors int `json:"validation_errors"`
	InsecureFiles    int `json:"insecure_files"`
}

// Add folds other into integrity.
func (integrity *SQLiteLedgerIntegrity) Add(other SQLiteLedgerIntegrity) {
	integrity.Files += other.Files
	integrity.Rows += other.Rows
	integrity.ParseErrors += other.ParseErrors
	integrity.ValidationErrors += other.ValidationErrors
	integrity.InsecureFiles += other.InsecureFiles
}

// SQLiteLedgerQuery is one read of a ledger. Query must select
// (timestamp unix nanos, event name, payload). Validate returns an error for
// a payload the owner would reject.
type SQLiteLedgerQuery struct {
	Query    string
	Args     []any
	Validate func(tsNS int64, event string, payload []byte) error
}

// AuditSQLiteLedger checks the database at path and its -wal and -shm
// files, then runs each query read-only. A missing database is an empty
// ledger. A database that cannot be opened or read counts as a parse error,
// as an unreadable JSONL file does.
func AuditSQLiteLedger(path string, queries ...SQLiteLedgerQuery) SQLiteLedgerIntegrity {
	var integrity SQLiteLedgerIntegrity
	if _, err := os.Lstat(path); errors.Is(err, os.ErrNotExist) {
		return integrity
	}
	for _, file := range []string{path, path + "-wal", path + "-shm"} {
		info, err := os.Lstat(file)
		if err != nil {
			if !errors.Is(err, os.ErrNotExist) {
				integrity.ParseErrors++
			}
			continue
		}
		integrity.Files++
		if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() || info.Mode().Perm()&0o077 != 0 {
			integrity.InsecureFiles++
		}
	}
	db, err := openTelemetrySQLite(path, true, false)
	if err != nil {
		integrity.ParseErrors++
		return integrity
	}
	defer db.Close()
	for _, query := range queries {
		rows, err := db.Query(query.Query, query.Args...)
		if err != nil {
			if !strings.Contains(err.Error(), "no such table") {
				integrity.ParseErrors++
			}
			continue
		}
		for rows.Next() {
			var tsNS int64
			var event string
			var payload []byte
			if err := rows.Scan(&tsNS, &event, &payload); err != nil {
				integrity.ParseErrors++
				continue
			}
			integrity.Rows++
			if err := query.Validate(tsNS, event, payload); err != nil {
				if json.Valid(payload) {
					integrity.ValidationErrors++
				} else {
					integrity.ParseErrors++
				}
			}
		}
		if rows.Err() != nil {
			integrity.ParseErrors++
		}
		_ = rows.Close()
	}
	return integrity
}

// rowKeyMatches checks the indexed columns against the payload they were
// derived from. Readers dedupe and window on the columns, so a mismatch
// would hide or misplace the row.
func rowKeyMatches(tsNS int64, column string, at time.Time, event string) error {
	if at.IsZero() || at.UTC().UnixNano() != tsNS {
		return fmt.Errorf("timestamp column %d does not match payload %s", tsNS, at.Format(time.RFC3339Nano))
	}
	if column != event {
		return fmt.Errorf("event column %q does not match payload %q", column, event)
	}
	return nil
}

// AuditTelemetrySQLite checks telemetry.sqlite event and action rows with
// timestamps in [since, until].
func AuditTelemetrySQLite(dir string, since, until time.Time) SQLiteLedgerIntegrity {
	window := []any{since.UTC().UnixNano(), until.UTC().UnixNano()}
	return AuditSQLiteLedger(filepath.Join(dir, telemetrySQLiteFile),
		SQLiteLedgerQuery{
			Query: `SELECT ts_ns, event, payload FROM telemetry_events WHERE ts_ns >= ? AND ts_ns <= ?`,
			Args:  window,
			Validate: func(tsNS int64, column string, payload []byte) error {
				var event TelemetryEvent
				if err := json.Unmarshal(payload, &event); err != nil {
					return err
				}
				return rowKeyMatches(tsNS, column, event.Timestamp, event.Event)
			},
		},
		SQLiteLedgerQuery{
			Query: `SELECT ts_ns, '', payload FROM telemetry_actions WHERE ts_ns >= ? AND ts_ns <= ?`,
			Args:  window,
			Validate: func(tsNS int64, _ string, payload []byte) error {
				var action Action
				if err := json.Unmarshal(payload, &action); err != nil {
					return err
				}
				if err := validateTelemetryAction(action); err != nil {
					return err
				}
				return rowKeyMatches(tsNS, "", action.Timestamp, "")
			},
		},
	)
}

// AuditWorkEventSQLite checks the work events the SQLite writer owns (not
// rows indexed from legacy JSONL shards) with timestamps in [since, until].
func AuditWorkEventSQLite(dir string, since, until time.Time) SQLiteLedgerIntegrity {
	return AuditSQLiteLedger(filepath.Join(dir, workEventIndexName),
		SQLiteLedgerQuery{
			Query: `SELECT ts_unix_nano, event, row_json FROM work_events WHERE shard = ? AND ts_unix_nano >= ? AND ts_unix_nano <= ?`,
			Args:  []any{workEventSQLiteShard, since.UTC().UnixNano(), until.UTC().UnixNano()},
			Validate: func(tsNS int64, column string, payload []byte) error {
				var event WorkEvent
				if err := json.Unmarshal(payload, &event); err != nil {
					return err
				}
				if err := event.Validate(); err != nil {
					return err
				}
				return rowKeyMatches(tsNS, column, event.Timestamp, string(event.Event))
			},
		},
	)
}
