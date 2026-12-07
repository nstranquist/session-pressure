package spdb

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
)

// PrivateFiles makes the SQLite database at path owner-only before a writer
// opens it. It creates the database file with mode 0600 when it is missing,
// because SQLite gives a new -wal, -shm or -journal file the mode of the
// database file: a database created by Open under umask 022 is 0644, so its
// side files stay readable by others even after the database is chmodded.
// It also tightens a database, -wal or -shm file that an older writer left
// wider. It refuses a database or side file that is a symlink or not a
// regular file, so a writer never follows a planted link.
//
// It never opens a file that already exists. Closing any descriptor for a
// file drops every fcntl lock this process holds on it, including the locks
// of a live SQLite connection to the same store in this process. Another
// process could then take the exclusive lock, checkpoint and remove the WAL
// under that connection. So a missing database is created with O_EXCL, and
// existing files are checked and tightened by path.
func PrivateFiles(path string) error {
	file, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE|os.O_EXCL|syscall.O_NOFOLLOW, 0o600)
	switch {
	case err == nil:
		if err := file.Close(); err != nil {
			return err
		}
	case !errors.Is(err, os.ErrExist):
		return err
	}
	for _, name := range []string{path, path + "-wal", path + "-shm"} {
		info, err := os.Lstat(name)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("sqlite store file %s is a symlink", filepath.Base(name))
		}
		if !info.Mode().IsRegular() {
			return fmt.Errorf("sqlite store file %s is not a regular file", filepath.Base(name))
		}
		if info.Mode().Perm()&0o077 != 0 {
			if err := os.Chmod(name, 0o600); err != nil && !errors.Is(err, os.ErrNotExist) {
				return err
			}
		}
	}
	return nil
}
