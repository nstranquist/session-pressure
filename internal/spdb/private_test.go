package spdb

import (
	"net/url"
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

func TestPrivateFilesKeepsWALAndSHMOwnerOnly(t *testing.T) {
	// The default umask leaves new files group and world readable.
	previous := syscall.Umask(0o022)
	defer syscall.Umask(previous)
	path := filepath.Join(t.TempDir(), "ledger.sqlite")
	if err := PrivateFiles(path); err != nil {
		t.Fatal(err)
	}
	query := url.Values{}
	query.Add("_pragma", "journal_mode(WAL)")
	db, err := Open((&url.URL{Scheme: "file", Path: path, RawQuery: query.Encode()}).String())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`CREATE TABLE rows (id INTEGER PRIMARY KEY)`); err != nil {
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

	// A WAL an older writer left world readable is tightened on next open.
	if err := os.Chmod(path+"-wal", 0o644); err != nil {
		t.Fatal(err)
	}
	if err := PrivateFiles(path); err != nil {
		t.Fatal(err)
	}
	if info, err := os.Stat(path + "-wal"); err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("wal after PrivateFiles = %v err=%v", info.Mode().Perm(), err)
	}
}

func TestPrivateFilesRefusesLinksAndNonRegularSideFiles(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "elsewhere.sqlite")
	if err := os.WriteFile(target, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "linked.sqlite")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	if err := PrivateFiles(link); err == nil {
		t.Fatal("PrivateFiles followed a symlinked database")
	}
	if info, err := os.Stat(target); err != nil || info.Mode().Perm() != 0o644 {
		t.Fatalf("link target changed: mode=%v err=%v", info.Mode().Perm(), err)
	}

	path := filepath.Join(dir, "ledger.sqlite")
	if err := os.Mkdir(path+"-wal", 0o700); err != nil {
		t.Fatal(err)
	}
	if err := PrivateFiles(path); err == nil {
		t.Fatal("PrivateFiles accepted a directory as the -wal file")
	}
}
