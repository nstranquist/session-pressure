package spdb

import (
	"errors"
	"os"
)

// PrivateFiles makes the SQLite database at path owner-only before a writer
// opens it. It creates the database file with mode 0600 when it is missing,
// because SQLite gives a new -wal or -shm file the mode of the database
// file: a database created by Open under umask 022 is 0644, so its WAL and
// shared-memory files stay readable by others even after the database is
// chmodded. It also tightens a database, -wal or -shm file that an older
// writer left wider.
func PrivateFiles(path string) error {
	file, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return err
	}
	if err := file.Close(); err != nil {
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
		if info.Mode().IsRegular() && info.Mode().Perm()&0o077 != 0 {
			if err := os.Chmod(name, 0o600); err != nil && !errors.Is(err, os.ErrNotExist) {
				return err
			}
		}
	}
	return nil
}
