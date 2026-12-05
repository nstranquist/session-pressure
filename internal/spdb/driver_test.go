package spdb

import (
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

func TestTranslatePragmaDSN(t *testing.T) {
	tests := []struct {
		name      string
		in        string
		wantBase  string
		wantQuery map[string]string
		unchanged bool
	}{
		{
			name:      "plain path",
			in:        "/tmp/example.sqlite",
			unchanged: true,
		},
		{
			name:      "memory",
			in:        ":memory:",
			unchanged: true,
		},
		{
			name:      "mode ro without pragma",
			in:        "file:/tmp/archive.sqlite?mode=ro",
			unchanged: true,
		},
		{
			name:     "standard wal pragmas with txlock",
			in:       "file:/tmp/events.sqlite?_pragma=busy_timeout%285000%29&_pragma=journal_mode%28WAL%29&_pragma=synchronous%28NORMAL%29&_txlock=immediate",
			wantBase: "file:/tmp/events.sqlite",
			wantQuery: map[string]string{
				"_busy_timeout": "5000",
				"_journal_mode": "WAL",
				"_synchronous":  "NORMAL",
				"_txlock":       "immediate",
			},
		},
		{
			name:     "readonly with immutable and busy timeout",
			in:       "file:/tmp/with%20space.sqlite?immutable=1&mode=ro&_pragma=busy_timeout(2000)",
			wantBase: "file:/tmp/with%20space.sqlite",
			wantQuery: map[string]string{
				"immutable":     "1",
				"mode":          "ro",
				"_busy_timeout": "2000",
			},
		},
		{
			name:     "foreign keys and equals syntax",
			in:       "file:/tmp/fk.sqlite?_pragma=foreign_keys(ON)&_pragma=synchronous='FULL'&_pragma=busy_timeout=3000",
			wantBase: "file:/tmp/fk.sqlite",
			wantQuery: map[string]string{
				"_foreign_keys": "ON",
				"_synchronous":  "FULL",
				"_busy_timeout": "3000",
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := translatePragmaDSN(tc.in)
			if tc.unchanged {
				if got != tc.in {
					t.Fatalf("translatePragmaDSN(%q) = %q, want unchanged", tc.in, got)
				}
				return
			}
			base, rawQuery, found := strings.Cut(got, "?")
			if !found {
				t.Fatalf("translatePragmaDSN(%q) = %q, expected query string", tc.in, got)
			}
			if base != tc.wantBase {
				t.Fatalf("base = %q, want %q", base, tc.wantBase)
			}
			q, err := url.ParseQuery(rawQuery)
			if err != nil {
				t.Fatalf("parse translated query %q: %v", rawQuery, err)
			}
			if _, hasPragma := q["_pragma"]; hasPragma {
				t.Fatalf("translated query still contains _pragma: %q", rawQuery)
			}
			if len(q) != len(tc.wantQuery) {
				t.Fatalf("translated params = %v, want %v", q, tc.wantQuery)
			}
			for k, want := range tc.wantQuery {
				if gotVal := q.Get(k); gotVal != want {
					t.Fatalf("param %q = %q, want %q (full=%q)", k, gotVal, want, got)
				}
			}
		})
	}
}

func TestOpenPragmasAndReadOnly(t *testing.T) {
	path := filepath.Join(t.TempDir(), "dir with space", "state.sqlite")
	q := url.Values{}
	q.Add("_pragma", "busy_timeout(4500)")
	q.Add("_pragma", "journal_mode(WAL)")
	q.Add("_pragma", "synchronous(FULL)")
	q.Add("_pragma", "foreign_keys(ON)")
	q.Set("_txlock", "immediate")

	// Parent dir must exist before SQLite creates the file.
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	rwDSN := (&url.URL{Scheme: "file", Path: path, RawQuery: q.Encode()}).String()
	db, err := Open(rwDSN)
	if err != nil {
		t.Fatalf("Open(%q): %v", rwDSN, err)
	}
	defer db.Close()

	var busyTimeout int
	if err := db.QueryRow(`PRAGMA busy_timeout`).Scan(&busyTimeout); err != nil || busyTimeout != 4500 {
		t.Fatalf("busy_timeout = %d err=%v, want 4500", busyTimeout, err)
	}
	var journalMode string
	if err := db.QueryRow(`PRAGMA journal_mode`).Scan(&journalMode); err != nil || strings.ToLower(journalMode) != "wal" {
		t.Fatalf("journal_mode = %q err=%v, want wal", journalMode, err)
	}
	var syncMode int
	if err := db.QueryRow(`PRAGMA synchronous`).Scan(&syncMode); err != nil || syncMode != 2 {
		t.Fatalf("synchronous = %d err=%v, want 2 (FULL)", syncMode, err)
	}
	var foreignKeys int
	if err := db.QueryRow(`PRAGMA foreign_keys`).Scan(&foreignKeys); err != nil || foreignKeys != 1 {
		t.Fatalf("foreign_keys = %d err=%v, want 1", foreignKeys, err)
	}

	if _, err := db.Exec(`CREATE TABLE items (id INTEGER PRIMARY KEY, val TEXT NOT NULL)`); err != nil {
		t.Fatalf("create table: %v", err)
	}
	var wg sync.WaitGroup
	errs := make(chan error, 4)
	for i := range 4 {
		wg.Add(1)
		go func(n int) {
			defer wg.Done()
			_, err := db.Exec(`INSERT INTO items (val) VALUES (?)`, n)
			errs <- err
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("concurrent insert: %v", err)
		}
	}

	roQuery := url.Values{}
	roQuery.Set("mode", "ro")
	roQuery.Add("_pragma", "busy_timeout(2000)")
	roDSN := (&url.URL{Scheme: "file", Path: path, RawQuery: roQuery.Encode()}).String()
	roDB, err := Open(roDSN)
	if err != nil {
		t.Fatalf("Open read-only: %v", err)
	}
	defer roDB.Close()

	var count int
	if err := roDB.QueryRow(`SELECT COUNT(*) FROM items`).Scan(&count); err != nil || count != 4 {
		t.Fatalf("read-only count = %d err=%v, want 4", count, err)
	}
	if _, err := roDB.Exec(`INSERT INTO items (val) VALUES ('blocked')`); err == nil {
		t.Fatal("expected write on mode=ro connection to fail")
	}
}
