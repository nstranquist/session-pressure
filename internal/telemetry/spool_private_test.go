package telemetry

import (
	"net/url"
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/nstranquist/session-pressure/internal/spdb"
)

func requireOwnerOnlySpool(t *testing.T, path string) {
	t.Helper()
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

func TestProductSpoolSideFilesStayOwnerOnly(t *testing.T) {
	defer syscall.Umask(syscall.Umask(0o022))
	path := filepath.Join(t.TempDir(), ProductEventSpoolFilename)
	t.Cleanup(func() {
		productSpoolMu.Lock()
		resetProductSpoolCacheLocked()
		productSpoolMu.Unlock()
	})
	if err := appendProductEventSpool(path, `{"event":"first"}`); err != nil {
		t.Fatal(err)
	}
	// The cached writer connection keeps the side files open.
	requireOwnerOnlySpool(t, path)

	// An older writer left the side files world readable, and a reader
	// keeps them alive across the writer's reopen.
	reader, err := spdb.Open((&url.URL{Scheme: "file", Path: path, RawQuery: "mode=ro"}).String())
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	var rows int
	if err := reader.QueryRow(`SELECT COUNT(*) FROM telemetry_spool_events`).Scan(&rows); err != nil || rows != 1 {
		t.Fatalf("rows=%d err=%v", rows, err)
	}
	for _, side := range []string{path + "-wal", path + "-shm"} {
		if err := os.Chmod(side, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	productSpoolMu.Lock()
	resetProductSpoolCacheLocked()
	productSpoolMu.Unlock()
	if err := appendProductEventSpool(path, `{"event":"second"}`); err != nil {
		t.Fatal(err)
	}
	requireOwnerOnlySpool(t, path)
}
