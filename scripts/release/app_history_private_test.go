package main

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

// The history store and its archive snapshot hold install receipts, so both
// stay owner-only under the default umask.
func TestAppHistoryStoreAndSnapshotStayOwnerOnly(t *testing.T) {
	defer syscall.Umask(syscall.Umask(0o022))
	h, root, _, _, _ := historyFixture(t)
	if err := h.maintain(root); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{
		filepath.Join(h.dir, "history.sqlite"),
		filepath.Join(root, filepath.Base(h.dir), "history.sqlite"),
	} {
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm() != 0o600 {
			t.Fatalf("%s mode = %v, want 0600", path, info.Mode().Perm())
		}
	}
}
