package gocachelru

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

func requireOwnerOnlyIndex(t *testing.T, path string) {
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

// The index is owner-only from creation, and an index an older version left
// world readable is tightened before SQLite creates its side files.
func TestIndexAndSideFilesStayOwnerOnly(t *testing.T) {
	defer syscall.Umask(syscall.Umask(0o022))
	dir := t.TempDir()
	path := filepath.Join(dir, indexDBFile)
	c, err := New(dir, 1<<30)
	if err != nil {
		t.Fatal(err)
	}
	putOne(t, c, 1, "first", "payload")
	requireOwnerOnlyIndex(t, path)
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}

	if err := os.Chmod(path, 0o644); err != nil {
		t.Fatal(err)
	}
	c, err = New(dir, 1<<30)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	putOne(t, c, 2, "second", "payload")
	requireOwnerOnlyIndex(t, path)
}
