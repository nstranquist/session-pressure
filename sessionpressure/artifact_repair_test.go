package sessionpressure

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// promoteTestArtifact installs a helper with known bytes into a fresh data
// directory and returns the data directory and the installed artifact.
func promoteTestArtifact(t *testing.T, body string) (string, InstalledArtifact) {
	t.Helper()
	home := t.TempDir()
	source := filepath.Join(home, "candidate")
	if err := os.WriteFile(source, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	dataDir := filepath.Join(home, "data")
	artifact, err := promoteArtifact(source, dataDir, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	return dataDir, artifact
}

func requireArtifactModes(t *testing.T, artifact InstalledArtifact, file, dir os.FileMode) {
	t.Helper()
	fileInfo, err := os.Lstat(artifact.Path)
	if err != nil {
		t.Fatal(err)
	}
	dirInfo, err := os.Lstat(filepath.Dir(artifact.Path))
	if err != nil {
		t.Fatal(err)
	}
	if fileInfo.Mode().Perm() != file || dirInfo.Mode().Perm() != dir {
		t.Fatalf("modes helper=%04o dir=%04o, want %04o and %04o", fileInfo.Mode().Perm(), dirInfo.Mode().Perm(), file, dir)
	}
}

func TestPromoteArtifactClosesAnOpenArtifactDirectory(t *testing.T) {
	home := t.TempDir()
	source := filepath.Join(home, "candidate")
	if err := os.WriteFile(source, []byte("known-good"), 0o755); err != nil {
		t.Fatal(err)
	}
	digest, err := fileSHA256(source)
	if err != nil {
		t.Fatal(err)
	}
	dataDir := filepath.Join(home, "data")
	// A copy that did not keep modes left the content-addressed directory
	// open before this install.
	open := filepath.Join(dataDir, "artifacts", "sha256-"+digest)
	if err := os.MkdirAll(open, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(open, 0o755); err != nil {
		t.Fatal(err)
	}
	artifact, err := promoteArtifact(source, dataDir, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	requireArtifactModes(t, artifact, artifactFileMode, artifactDirMode)
}

func TestRepairInstalledArtifactModesRestoresDriftedModes(t *testing.T) {
	dataDir, artifact := promoteTestArtifact(t, "known-good")
	if err := os.Chmod(artifact.Path, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(filepath.Dir(artifact.Path), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := VerifyInstalledArtifact(dataDir); err == nil || !strings.Contains(err.Error(), "mode is 0755, want 0555") {
		t.Fatalf("verify before repair: %v", err)
	}
	repair, err := RepairInstalledArtifactModes(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	if !repair.Repaired || repair.FileModeBefore != 0o755 || repair.DirModeBefore != 0o755 {
		t.Fatalf("repair = %+v", repair)
	}
	requireArtifactModes(t, artifact, artifactFileMode, artifactDirMode)
	if _, err := VerifyInstalledArtifact(dataDir); err != nil {
		t.Fatalf("verify after repair: %v", err)
	}
}

func TestRepairInstalledArtifactModesRestoresAnOpenDirectoryAlone(t *testing.T) {
	dataDir, artifact := promoteTestArtifact(t, "known-good")
	if err := os.Chmod(filepath.Dir(artifact.Path), 0o755); err != nil {
		t.Fatal(err)
	}
	repair, err := RepairInstalledArtifactModes(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	if !repair.Repaired || repair.FileModeBefore != artifactFileMode || repair.DirModeBefore != 0o755 {
		t.Fatalf("repair = %+v", repair)
	}
	requireArtifactModes(t, artifact, artifactFileMode, artifactDirMode)
}

func TestRepairInstalledArtifactModesLeavesAChangedHelper(t *testing.T) {
	dataDir, artifact := promoteTestArtifact(t, "known-good")
	if err := os.Chmod(artifact.Path, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(artifact.Path, []byte("changed"), 0o755); err != nil {
		t.Fatal(err)
	}
	repair, err := RepairInstalledArtifactModes(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	if repair.Repaired {
		t.Fatalf("repaired a helper whose bytes no longer match: %+v", repair)
	}
	requireArtifactModes(t, artifact, 0o755, artifactDirMode)
	if _, err := VerifyInstalledArtifact(dataDir); err == nil {
		t.Fatal("verify accepted a changed helper")
	}
}

func TestRepairInstalledArtifactModesLeavesCorrectModesAlone(t *testing.T) {
	dataDir, artifact := promoteTestArtifact(t, "known-good")
	repair, err := RepairInstalledArtifactModes(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	if repair.Repaired {
		t.Fatalf("repair = %+v", repair)
	}
	requireArtifactModes(t, artifact, artifactFileMode, artifactDirMode)
}

func TestRepairInstalledArtifactModesLeavesASymlinkedHelper(t *testing.T) {
	dataDir, artifact := promoteTestArtifact(t, "known-good")
	outside := filepath.Join(t.TempDir(), "outside")
	body, err := os.ReadFile(artifact.Path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(outside, body, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(filepath.Dir(artifact.Path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(artifact.Path); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, artifact.Path); err != nil {
		t.Fatal(err)
	}
	repair, err := RepairInstalledArtifactModes(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	if repair.Repaired {
		t.Fatalf("repaired through a symlink: %+v", repair)
	}
	info, err := os.Stat(outside)
	if err != nil || info.Mode().Perm() != 0o755 {
		t.Fatalf("symlink target mode changed: %v %v", info, err)
	}
}

func TestRepairInstalledArtifactModesWithoutManifestDoesNothing(t *testing.T) {
	repair, err := RepairInstalledArtifactModes(t.TempDir())
	if err != nil || repair.Repaired {
		t.Fatalf("repair = %+v err = %v", repair, err)
	}
}
