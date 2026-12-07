package spdb

import (
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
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

// A writer that prepares a store must not drop the locks of a live
// connection to the same store in this process. If it did, another process
// that closes its connection would take the exclusive lock, checkpoint and
// remove the WAL under the live connection.
func TestPrivateFilesKeepsALiveConnectionsLocks(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ledger.sqlite")
	if err := PrivateFiles(path); err != nil {
		t.Fatal(err)
	}
	live, err := Open(walDSN(path))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { live.Close() })
	if _, err := live.Exec(`CREATE TABLE rows (id INTEGER PRIMARY KEY)`); err != nil {
		t.Fatal(err)
	}
	if _, err := live.Exec(`INSERT INTO rows DEFAULT VALUES`); err != nil {
		t.Fatal(err)
	}
	if err := PrivateFiles(path); err != nil {
		t.Fatal(err)
	}
	probe := exec.Command(os.Args[0], "-test.run=^TestPrivateFilesLockProbeProcess$", "-test.count=1")
	probe.Env = append(os.Environ(), lockProbeEnv+"="+path)
	if out, err := probe.CombinedOutput(); err != nil {
		t.Fatalf("probe process: %v\n%s", err, out)
	}
	if _, err := os.Stat(path + "-wal"); err != nil {
		t.Fatalf("another process removed the live store's WAL after PrivateFiles: %v", err)
	}
	if _, err := live.Exec(`INSERT INTO rows DEFAULT VALUES`); err != nil {
		t.Fatalf("live connection after the probe: %v", err)
	}
}

const lockProbeEnv = "SPDB_LOCK_PROBE"

// The same rule with the database file's own locks: a read transaction
// holds a SHARED lock on a rollback-journal database, so another process
// must not commit a write until it ends. PrivateFiles must not release it.
func TestPrivateFilesKeepsALiveReadersSharedLock(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ledger.sqlite")
	if err := PrivateFiles(path); err != nil {
		t.Fatal(err)
	}
	live, err := Open((&url.URL{Scheme: "file", Path: path}).String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { live.Close() })
	if _, err := live.Exec(`CREATE TABLE rows (id INTEGER PRIMARY KEY)`); err != nil {
		t.Fatal(err)
	}
	tx, err := live.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	var n int
	if err := tx.QueryRow(`SELECT count(*) FROM rows`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if err := PrivateFiles(path); err != nil {
		t.Fatal(err)
	}
	probe := exec.Command(os.Args[0], "-test.run=^TestPrivateFilesWriteProbeProcess$", "-test.count=1", "-test.v")
	probe.Env = append(os.Environ(), writeProbeEnv+"="+path)
	out, err := probe.CombinedOutput()
	if err != nil {
		t.Fatalf("probe process: %v\n%s", err, out)
	}
	if !strings.Contains(string(out), "probe write: busy") {
		t.Fatalf("another process committed a write while a reader held the database:\n%s", out)
	}
}

const writeProbeEnv = "SPDB_WRITE_PROBE"

// TestPrivateFilesWriteProbeProcess runs only as the child process of
// TestPrivateFilesKeepsALiveReadersSharedLock. It tries one write without
// waiting and logs whether the reader's SHARED lock stopped it.
func TestPrivateFilesWriteProbeProcess(t *testing.T) {
	path := os.Getenv(writeProbeEnv)
	if path == "" {
		t.Skip("runs only as the child of TestPrivateFilesKeepsALiveReadersSharedLock")
	}
	query := url.Values{}
	query.Add("_pragma", "busy_timeout(0)")
	db, err := Open((&url.URL{Scheme: "file", Path: path, RawQuery: query.Encode()}).String())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`INSERT INTO rows DEFAULT VALUES`); err != nil {
		if strings.Contains(strings.ToLower(err.Error()), "locked") || strings.Contains(strings.ToLower(err.Error()), "busy") {
			t.Log("probe write: busy")
			return
		}
		t.Fatal(err)
	}
	t.Log("probe write: committed")
}

// TestPrivateFilesLockProbeProcess runs only as the child process of
// TestPrivateFilesKeepsALiveConnectionsLocks. It opens and closes the store
// from another process; SQLite removes the WAL on close when it can take the
// exclusive lock, which means no other connection holds the database.
func TestPrivateFilesLockProbeProcess(t *testing.T) {
	path := os.Getenv(lockProbeEnv)
	if path == "" {
		t.Skip("runs only as the child of TestPrivateFilesKeepsALiveConnectionsLocks")
	}
	db, err := Open(walDSN(path))
	if err != nil {
		t.Fatal(err)
	}
	var n int
	if err := db.QueryRow(`SELECT count(*) FROM rows`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
}

func walDSN(path string) string {
	query := url.Values{}
	query.Add("_pragma", "journal_mode(WAL)")
	return (&url.URL{Scheme: "file", Path: path, RawQuery: query.Encode()}).String()
}
