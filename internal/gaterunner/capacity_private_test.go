package gaterunner

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

// requireOwnerOnlySQLite fails unless the database and the side files SQLite
// keeps beside it while a connection is open are mode 0600.
func requireOwnerOnlySQLite(t *testing.T, path string, sides ...string) {
	t.Helper()
	for _, name := range append([]string{path}, sides...) {
		info, err := os.Stat(name)
		if err != nil {
			t.Fatalf("%s: %v", filepath.Base(name), err)
		}
		if info.Mode().Perm() != 0o600 {
			t.Fatalf("%s mode = %v, want 0600", filepath.Base(name), info.Mode().Perm())
		}
	}
}

func TestCapacityStoreAndArchiveStayOwnerOnly(t *testing.T) {
	// Runners default to umask 022, which makes new files world readable.
	defer syscall.Umask(syscall.Umask(0o022))
	dir := t.TempDir()
	s, err := openCapacityStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	base := time.Unix(1794700000, 0).UTC()
	for index, rx := range []uint64{1000, 61000} {
		if err := s.record("h", base.Add(time.Duration(index)*time.Minute), &NetworkUse{Interface: "eth0", RxBytesSinceBoot: rx, bootID: "a"}); err != nil {
			t.Fatal(err)
		}
	}
	path := filepath.Join(dir, capacityStoreName)
	requireOwnerOnlySQLite(t, path, path+"-wal", path+"-shm")

	s.archiveDir = t.TempDir()
	now := base.Add(capacityStoreRetention + 26*time.Hour)
	if err := s.prune(now); err != nil {
		t.Fatal(err)
	}
	requireOwnerOnlySQLite(t, filepath.Join(s.archiveDir, now.UTC().Format("2006-01")+".sqlite"))
}
