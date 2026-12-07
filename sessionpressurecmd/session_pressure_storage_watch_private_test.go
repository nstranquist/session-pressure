package sessionpressurecmd

import (
	"net/url"
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/nstranquist/session-pressure/internal/spdb"
)

// A store an older version left world readable gets owner-only side files on
// the next write. A reader holds the WAL open so the side files outlive the
// writer's connection, as they do while another process reads the log.
func TestStorageWatchLogTightensAnOlderWideStore(t *testing.T) {
	defer syscall.Umask(syscall.Umask(0o022))
	path := filepath.Join(t.TempDir(), "storage-watch-alerts.sqlite")
	if err := appendStorageWatchLog(path, map[string]any{"alert": "first"}); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, 0o644); err != nil {
		t.Fatal(err)
	}
	reader, err := spdb.Open((&url.URL{Scheme: "file", Path: path, RawQuery: "mode=ro"}).String())
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	var rows int
	if err := reader.QueryRow(`SELECT COUNT(*) FROM storage_watch_alerts`).Scan(&rows); err != nil || rows != 1 {
		t.Fatalf("rows=%d err=%v", rows, err)
	}
	if err := appendStorageWatchLog(path, map[string]any{"alert": "second"}); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{path, path + "-wal", path + "-shm"} {
		info, err := os.Stat(name)
		if err != nil {
			t.Fatalf("%s: %v", filepath.Base(name), err)
		}
		if info.Mode().Perm() != 0o600 {
			t.Fatalf("%s mode = %v, want 0600", filepath.Base(name), info.Mode().Perm())
		}
	}
}
