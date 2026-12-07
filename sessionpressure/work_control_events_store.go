package sessionpressure

import (
	"bufio"
	"bytes"
	"database/sql"
	"errors"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/nstranquist/session-pressure/internal/spdb"
)

const workControlEventsSQLiteFile = "work-control-events.sqlite"

func workControlEventsSQLitePath(dir string) string {
	return filepath.Join(dir, workControlEventsSQLiteFile)
}

func openWorkControlEventsSQLite(path string, readOnly bool) (*sql.DB, error) {
	if !readOnly {
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			return nil, err
		}
		if err := spdb.PrivateFiles(path); err != nil {
			return nil, err
		}
	}
	query := url.Values{}
	query.Add("_pragma", "busy_timeout(5000)")
	if readOnly {
		query.Set("mode", "ro")
	} else {
		query.Add("_pragma", "journal_mode(WAL)")
		query.Add("_pragma", "synchronous(NORMAL)")
	}
	db, err := spdb.Open((&url.URL{Scheme: "file", Path: path, RawQuery: query.Encode()}).String())
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	if !readOnly {
		if _, err := db.Exec(`
			CREATE TABLE IF NOT EXISTS work_control_events (
				id INTEGER PRIMARY KEY AUTOINCREMENT,
				ts_ns INTEGER NOT NULL,
				event TEXT NOT NULL,
				payload TEXT NOT NULL
			);
			CREATE INDEX IF NOT EXISTS idx_work_control_events_ts ON work_control_events(ts_ns);
			CREATE INDEX IF NOT EXISTS idx_work_control_events_event_ts ON work_control_events(event, ts_ns);
		`); err != nil {
			_ = db.Close()
			return nil, err
		}
	}
	return db, nil
}

func appendWorkControlEventSQLite(dir string, ts time.Time, event string, body []byte) error {
	db, err := openWorkControlEventsSQLite(workControlEventsSQLitePath(dir), false)
	if err != nil {
		return err
	}
	defer db.Close()
	_, err = db.Exec(
		`INSERT INTO work_control_events (ts_ns, event, payload) VALUES (?, ?, ?)`,
		ts.UTC().UnixNano(), event, string(body),
	)
	return err
}

func readWorkControlEventPayloadsSQLite(dir string, since time.Time, names ...string) ([][]byte, error) {
	path := workControlEventsSQLitePath(dir)
	if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
		return nil, nil
	} else if err != nil {
		return nil, err
	}
	db, err := openWorkControlEventsSQLite(path, true)
	if err != nil {
		return nil, err
	}
	defer db.Close()
	var clauses []string
	var args []any
	if !since.IsZero() {
		clauses = append(clauses, "ts_ns >= ?")
		args = append(args, since.UTC().UnixNano())
	}
	if len(names) > 0 {
		placeholders := make([]string, len(names))
		for i, name := range names {
			placeholders[i] = "?"
			args = append(args, name)
		}
		clauses = append(clauses, "event IN ("+strings.Join(placeholders, ",")+")")
	}
	query := "SELECT payload FROM work_control_events"
	if len(clauses) > 0 {
		query += " WHERE " + strings.Join(clauses, " AND ")
	}
	query += " ORDER BY ts_ns ASC, id ASC"
	sqlRows, err := db.Query(query, args...)
	if err != nil {
		if strings.Contains(err.Error(), "no such table") {
			return nil, nil
		}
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

// readControlEventBytes returns newline-delimited JSON rows across both the
// SQLite work-control ledger and any legacy work-control-events.jsonl file.
func readControlEventBytes(dir string) ([]byte, error) {
	var buf bytes.Buffer
	if legacy, err := os.Open(filepath.Join(dir, "work-control-events.jsonl")); err == nil {
		scanner := bufio.NewScanner(legacy)
		scanner.Buffer(make([]byte, 64<<10), 1<<20)
		for scanner.Scan() {
			line := bytes.TrimSpace(scanner.Bytes())
			if len(line) == 0 {
				continue
			}
			buf.Write(line)
			buf.WriteByte('\n')
		}
		_ = legacy.Close()
	}
	sqliteRows, err := readWorkControlEventPayloadsSQLite(dir, time.Time{})
	if err != nil {
		return nil, err
	}
	for _, raw := range sqliteRows {
		buf.Write(raw)
		buf.WriteByte('\n')
	}
	return buf.Bytes(), nil
}
