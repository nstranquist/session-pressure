package sessionpressure

import (
	"context"
	"crypto/sha256"
	"debug/buildinfo"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/nstranquist/session-pressure/internal/filelock"
)

const artifactManifestSchemaVersion = 2
const artifactManifestMinimumSchemaVersion = 1
const artifactFileMode = 0o555

// artifactDirMode keeps each content-addressed artifact directory private.
const artifactDirMode = 0o700
const ArtifactRollbackCount = 2

const Version = "0.7.3"

// InstalledArtifact is the immutable helper revision selected for launchd.
// Ordinary repository builds never mutate this content-addressed path.
type InstalledArtifact struct {
	SchemaVersion int       `json:"schema_version"`
	SHA256        string    `json:"sha256"`
	Path          string    `json:"path"`
	InstalledAt   time.Time `json:"installed_at"`
	SizeBytes     int64     `json:"size_bytes,omitempty"`
	Version       string    `json:"version,omitempty"`
	GoVersion     string    `json:"go_version,omitempty"`
	ModulePath    string    `json:"module_path,omitempty"`
	ModuleVersion string    `json:"module_version,omitempty"`
	VCSRevision   string    `json:"vcs_revision,omitempty"`
	VCSModified   bool      `json:"vcs_modified,omitempty"`
	VCSBuildTime  string    `json:"vcs_build_time,omitempty"`
}

type ArtifactPruneEntry struct {
	SHA256     string    `json:"sha256"`
	Path       string    `json:"path"`
	SizeBytes  int64     `json:"size_bytes"`
	ModifiedAt time.Time `json:"modified_at"`
	Active     bool      `json:"active"`
	Retained   bool      `json:"retained"`
	Prune      bool      `json:"prune"`
	Pruned     bool      `json:"pruned"`
	SkipReason string    `json:"skip_reason,omitempty"`
}

type ArtifactPruneReport struct {
	SchemaVersion  int                  `json:"schema_version"`
	Applied        bool                 `json:"applied"`
	ActiveSHA256   string               `json:"active_sha256,omitempty"`
	RollbackCount  int                  `json:"rollback_count"`
	PruneCount     int                  `json:"prune_count"`
	PrunedCount    int                  `json:"pruned_count"`
	ReclaimBytes   int64                `json:"reclaim_bytes"`
	ReclaimedBytes int64                `json:"reclaimed_bytes"`
	Entries        []ArtifactPruneEntry `json:"entries"`
}

func ArtifactManifestPath(dir string) string {
	return filepath.Join(dir, "installed-artifact.json")
}

// ArtifactDrift compares the binary a promotion would install against the one
// currently installed. Coordinated work executes the installed artifact, not
// the repository build, so without this a rebuilt helper can sit unpromoted
// while every measurement silently describes the older revision.
type ArtifactDrift struct {
	Checked         bool   `json:"checked"`
	Drifted         bool   `json:"drifted"`
	CandidatePath   string `json:"candidate_path,omitempty"`
	CandidateSHA256 string `json:"candidate_sha256,omitempty"`
	InstalledSHA256 string `json:"installed_sha256,omitempty"`
	Detail          string `json:"detail,omitempty"`
	// SourceRevisions catches a partial promotion that the sha comparison
	// cannot: a current helper under a CLI or front door built earlier.
	SourceRevisions ArtifactSourceRevisions `json:"source_revisions"`
}

// InspectArtifactDrift is report-only and never fails closed: an unreadable
// candidate leaves Checked false rather than blocking artifact inspection.
func InspectArtifactDrift(candidateBinary, dir string) ArtifactDrift {
	drift := inspectArtifactSHA256Drift(candidateBinary, dir)
	// The candidate's revision is informational and only readable from a
	// build that records -ldflags; the installed helper falls back to the
	// resident's own report (see installedHelperSourceRevision).
	drift.SourceRevisions = inspectSourceRevisions(SourceRevision(), os.Getenv(FrontDoorRevisionEnv),
		installedHelperSourceRevision(dir), BinarySourceRevision(candidateBinary))
	return drift
}

// ResidentReport says whether the resident that launchd started is sampling.
// A launchd PID proves only that a process exists. A resident that crashes on
// start, or has not sampled yet, has written no report.
type ResidentReport struct {
	Ready          bool   `json:"ready"`
	PID            int    `json:"pid"`
	WaitedMS       int64  `json:"waited_ms"`
	SourceRevision string `json:"source_revision,omitempty"`
	Detail         string `json:"detail,omitempty"`
}

// WaitForResidentReport polls the latest report until the resident with pid,
// running the installed artifact, has written one, or until ctx ends. The
// resident samples once at start, so a healthy one reports within seconds.
func WaitForResidentReport(ctx context.Context, dir string, pid int, poll time.Duration) ResidentReport {
	started := time.Now()
	report := ResidentReport{PID: pid}
	installed, found, err := LoadInstalledArtifact(dir)
	switch {
	case pid <= 0:
		report.Detail = "launchd reported no resident pid"
		return report
	case err != nil || !found:
		report.Detail = "no installed artifact manifest to match the resident against"
		return report
	}
	if poll <= 0 {
		poll = 250 * time.Millisecond
	}
	store := NewTelemetryStore(dir)
	ticker := time.NewTicker(poll)
	defer ticker.Stop()
	for {
		if latest, ok := store.ReadLatest(); ok && latest.GuardPID == pid && latest.GuardBinarySHA256 == installed.SHA256 {
			report.Ready = true
			report.SourceRevision = strings.TrimSpace(latest.GuardSourceRevision)
			report.WaitedMS = time.Since(started).Milliseconds()
			return report
		}
		select {
		case <-ctx.Done():
			report.WaitedMS = time.Since(started).Milliseconds()
			report.Detail = "the resident wrote no report for the installed artifact before the deadline"
			return report
		case <-ticker.C:
		}
	}
}

// InspectArtifactSourceRevisions is the cheap revision-only probe for doctor.
func InspectArtifactSourceRevisions(dir string) ArtifactSourceRevisions {
	return inspectSourceRevisions(SourceRevision(), os.Getenv(FrontDoorRevisionEnv), installedHelperSourceRevision(dir), "")
}

// installedHelperSourceRevision reads the stamp from the installed helper's
// build info. A -trimpath build does not record -ldflags there, so fall back
// to the resident's own report, but only when the resident reports the exact
// installed binary; a report from any other binary is not evidence for it.
func installedHelperSourceRevision(dir string) string {
	installed, found, err := LoadInstalledArtifact(dir)
	if err != nil || !found {
		return ""
	}
	if revision := BinarySourceRevision(installed.Path); revision != "" {
		return revision
	}
	latest, ok := NewTelemetryStore(dir).ReadLatest()
	if !ok || latest.GuardBinarySHA256 == "" || latest.GuardBinarySHA256 != installed.SHA256 {
		return ""
	}
	return strings.TrimSpace(latest.GuardSourceRevision)
}

func inspectArtifactSHA256Drift(candidateBinary, dir string) ArtifactDrift {
	drift := ArtifactDrift{CandidatePath: candidateBinary}
	installed, found, err := LoadInstalledArtifact(dir)
	if err != nil {
		drift.Detail = err.Error()
		return drift
	}
	if !found {
		drift.Detail = "no installed artifact to compare"
		return drift
	}
	drift.InstalledSHA256 = installed.SHA256
	digest, hashErr := fileSHA256(candidateBinary)
	if hashErr != nil {
		drift.Detail = "hash promotion candidate: " + hashErr.Error()
		return drift
	}
	drift.CandidateSHA256 = digest
	drift.Checked = true
	drift.Drifted = digest != installed.SHA256
	if drift.Drifted {
		drift.Detail = "coordinated work runs the installed artifact; promote this build with `" + PromoteCommand() + "`"
	}
	return drift
}

func fileSHA256(path string) (string, error) {
	file, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer file.Close()
	hash := sha256.New()
	if _, err := io.Copy(hash, file); err != nil {
		return "", err
	}
	return hex.EncodeToString(hash.Sum(nil)), nil
}

func promoteArtifact(source, dir string, now time.Time) (InstalledArtifact, error) {
	digest, err := fileSHA256(source)
	if err != nil {
		return InstalledArtifact{}, fmt.Errorf("hash guard binary: %w", err)
	}
	artifactDir := filepath.Join(dir, "artifacts", "sha256-"+digest)
	artifactPath := filepath.Join(artifactDir, residentHelperName)
	if err := os.MkdirAll(artifactDir, artifactDirMode); err != nil {
		return InstalledArtifact{}, err
	}
	// MkdirAll keeps the mode of a directory that already exists, so a
	// directory left by a copy that did not keep modes stays open unless it
	// is set here.
	if dirInfo, err := os.Lstat(artifactDir); err != nil || !dirInfo.IsDir() {
		return InstalledArtifact{}, fmt.Errorf("promoted guard directory is not a directory")
	}
	if err := os.Chmod(artifactDir, artifactDirMode); err != nil {
		return InstalledArtifact{}, err
	}
	existingInfo, statErr := os.Lstat(artifactPath)
	if statErr == nil && !existingInfo.Mode().IsRegular() {
		return InstalledArtifact{}, fmt.Errorf("promoted guard binary is not a regular file")
	}
	if statErr != nil && !errors.Is(statErr, os.ErrNotExist) {
		return InstalledArtifact{}, fmt.Errorf("inspect promoted guard binary: %w", statErr)
	}
	existingDigest := ""
	if statErr == nil {
		existingDigest, err = fileSHA256(artifactPath)
		if err != nil {
			return InstalledArtifact{}, fmt.Errorf("verify promoted guard binary: %w", err)
		}
	}
	if existingDigest != digest {
		body, readErr := os.ReadFile(source)
		if readErr != nil {
			return InstalledArtifact{}, readErr
		}
		if writeErr := atomicWrite(artifactPath, body, artifactFileMode); writeErr != nil {
			return InstalledArtifact{}, writeErr
		}
		writtenDigest, verifyErr := fileSHA256(artifactPath)
		if verifyErr != nil || writtenDigest != digest {
			return InstalledArtifact{}, fmt.Errorf("promoted guard binary digest mismatch")
		}
	}
	// Content addressing prevents replacement-by-build; a read/execute-only
	// mode also rejects accidental in-place writes by ordinary tooling.
	if chmodErr := os.Chmod(artifactPath, artifactFileMode); chmodErr != nil {
		return InstalledArtifact{}, chmodErr
	}
	artifact := InstalledArtifact{
		SchemaVersion: artifactManifestSchemaVersion,
		SHA256:        digest,
		Path:          artifactPath,
		InstalledAt:   now.UTC(),
	}
	populateArtifactProvenance(&artifact)
	body, err := json.MarshalIndent(artifact, "", "  ")
	if err != nil {
		return InstalledArtifact{}, err
	}
	body = append(body, '\n')
	if err := atomicWrite(ArtifactManifestPath(dir), body, 0o600); err != nil {
		return InstalledArtifact{}, err
	}
	return artifact, nil
}

func LoadInstalledArtifact(dir string) (InstalledArtifact, bool, error) {
	body, err := os.ReadFile(ArtifactManifestPath(dir))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return InstalledArtifact{}, false, nil
		}
		return InstalledArtifact{}, false, err
	}
	var artifact InstalledArtifact
	if err := json.Unmarshal(body, &artifact); err != nil {
		return InstalledArtifact{}, true, fmt.Errorf("decode installed artifact: %w", err)
	}
	decodedDigest, decodeErr := hex.DecodeString(artifact.SHA256)
	if artifact.SchemaVersion < artifactManifestMinimumSchemaVersion || artifact.SchemaVersion > artifactManifestSchemaVersion || decodeErr != nil || len(decodedDigest) != sha256.Size || !validInstalledArtifactPath(dir, artifact.SHA256, artifact.Path) {
		return InstalledArtifact{}, true, fmt.Errorf("invalid installed artifact manifest")
	}
	return artifact, true, nil
}

// validInstalledArtifactPath accepts the public helper name and the factory
// compatibility name (ndev-session-pressure) already on installed machines.
func validInstalledArtifactPath(dir, digest, path string) bool {
	if !filepath.IsAbs(path) {
		return false
	}
	cleaned := filepath.Clean(path)
	name := filepath.Base(cleaned)
	if !isResidentHelperName(name) {
		return false
	}
	expected := filepath.Join(dir, "artifacts", "sha256-"+digest, name)
	return cleaned == filepath.Clean(expected)
}

func populateArtifactProvenance(artifact *InstalledArtifact) {
	info, err := os.Stat(artifact.Path)
	if err == nil {
		artifact.SizeBytes = info.Size()
	}
	artifact.Version = Version
	build, err := buildinfo.ReadFile(artifact.Path)
	if err != nil {
		return
	}
	artifact.GoVersion = build.GoVersion
	artifact.ModulePath = build.Main.Path
	artifact.ModuleVersion = build.Main.Version
	for _, setting := range build.Settings {
		switch setting.Key {
		case "vcs.revision":
			artifact.VCSRevision = setting.Value
		case "vcs.modified":
			artifact.VCSModified = setting.Value == "true"
		case "vcs.time":
			artifact.VCSBuildTime = setting.Value
		}
	}
}

// PruneArtifacts retains the active helper plus two newest verified rollback
// revisions. The default is a read-only plan; apply holds the install lock and
// removes only exact, content-addressed directories containing one regular
// helper file.
func PruneArtifacts(ctx context.Context, dir string, apply bool) (ArtifactPruneReport, error) {
	if !apply {
		return planArtifactPrune(dir)
	}
	unlock, err := filelock.AcquireContext(ctx, filepath.Join(dir, launchdInstallLockName), 15*time.Second)
	if err != nil {
		return ArtifactPruneReport{}, fmt.Errorf("acquire artifact prune lock: %w", err)
	}
	defer unlock()
	report, err := planArtifactPrune(dir)
	if err != nil {
		return report, err
	}
	return applyArtifactPrune(dir, report)
}

func pruneArtifactsUnlocked(dir string) (ArtifactPruneReport, error) {
	report, err := planArtifactPrune(dir)
	if err != nil {
		return report, err
	}
	return applyArtifactPrune(dir, report)
}

func applyArtifactPrune(dir string, report ArtifactPruneReport) (ArtifactPruneReport, error) {
	report.Applied = true
	for index := range report.Entries {
		entry := &report.Entries[index]
		if !entry.Prune {
			continue
		}
		if err := removeVerifiedArtifactDirectory(dir, *entry); err != nil {
			return report, err
		}
		entry.Pruned = true
		report.PrunedCount++
		report.ReclaimedBytes += entry.SizeBytes
	}
	return report, nil
}

func planArtifactPrune(dir string) (ArtifactPruneReport, error) {
	report := ArtifactPruneReport{SchemaVersion: 1, RollbackCount: ArtifactRollbackCount}
	manifest, found, err := LoadInstalledArtifact(dir)
	if err != nil {
		return report, err
	}
	if found {
		report.ActiveSHA256 = manifest.SHA256
	}
	root, err := filepath.Abs(filepath.Join(dir, "artifacts"))
	if err != nil {
		return report, err
	}
	children, err := os.ReadDir(root)
	if errors.Is(err, os.ErrNotExist) {
		return report, nil
	}
	if err != nil {
		return report, err
	}
	for _, child := range children {
		entry := inspectArtifactDirectory(root, child, report.ActiveSHA256)
		report.Entries = append(report.Entries, entry)
	}
	sort.Slice(report.Entries, func(left, right int) bool {
		if report.Entries[left].Active != report.Entries[right].Active {
			return report.Entries[left].Active
		}
		if !report.Entries[left].ModifiedAt.Equal(report.Entries[right].ModifiedAt) {
			return report.Entries[left].ModifiedAt.After(report.Entries[right].ModifiedAt)
		}
		return report.Entries[left].SHA256 < report.Entries[right].SHA256
	})
	rollbackRetained := 0
	for index := range report.Entries {
		entry := &report.Entries[index]
		if entry.SkipReason != "" {
			continue
		}
		if entry.Active {
			entry.Retained = true
			continue
		}
		if rollbackRetained < ArtifactRollbackCount {
			entry.Retained = true
			rollbackRetained++
			continue
		}
		entry.Prune = true
		report.PruneCount++
		report.ReclaimBytes += entry.SizeBytes
	}
	return report, nil
}

func inspectArtifactDirectory(root string, child os.DirEntry, activeDigest string) ArtifactPruneEntry {
	entry := ArtifactPruneEntry{Path: filepath.Join(root, child.Name())}
	if !child.IsDir() || child.Type()&os.ModeSymlink != 0 || !strings.HasPrefix(child.Name(), "sha256-") {
		entry.SkipReason = "not an exact content-addressed artifact directory"
		return entry
	}
	entry.SHA256 = strings.TrimPrefix(child.Name(), "sha256-")
	decoded, err := hex.DecodeString(entry.SHA256)
	if err != nil || len(decoded) != sha256.Size {
		entry.SkipReason = "invalid artifact digest directory"
		return entry
	}
	children, err := os.ReadDir(entry.Path)
	if err != nil || len(children) != 1 || !isResidentHelperName(children[0].Name()) || children[0].Type()&os.ModeSymlink != 0 {
		entry.SkipReason = "artifact directory has unexpected contents"
		return entry
	}
	binaryPath := filepath.Join(entry.Path, children[0].Name())
	info, err := os.Lstat(binaryPath)
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm() != artifactFileMode {
		entry.SkipReason = "artifact binary is missing, non-regular, or has the wrong mode"
		return entry
	}
	digest, err := fileSHA256(binaryPath)
	if err != nil || digest != entry.SHA256 {
		entry.SkipReason = "artifact binary digest does not match its directory"
		return entry
	}
	entry.Path = binaryPath
	entry.SizeBytes = info.Size()
	entry.ModifiedAt = info.ModTime().UTC()
	entry.Active = entry.SHA256 == activeDigest
	return entry
}

func removeVerifiedArtifactDirectory(dir string, entry ArtifactPruneEntry) error {
	root, err := filepath.Abs(filepath.Join(dir, "artifacts"))
	if err != nil {
		return err
	}
	expectedDirectory := filepath.Join(root, "sha256-"+entry.SHA256)
	name := filepath.Base(entry.Path)
	if !isResidentHelperName(name) {
		return errors.New("refuse unsafe artifact prune target")
	}
	expectedBinary := filepath.Join(expectedDirectory, name)
	if filepath.Clean(entry.Path) != expectedBinary || entry.Active || !entry.Prune {
		return errors.New("refuse unsafe artifact prune target")
	}
	verified := inspectArtifactDirectory(root, artifactDirectoryEntry{name: filepath.Base(expectedDirectory)}, "")
	if verified.SkipReason != "" || verified.SHA256 != entry.SHA256 || verified.Path != expectedBinary {
		return fmt.Errorf("artifact changed before prune: %s", entry.SHA256)
	}
	if err := os.Remove(expectedBinary); err != nil {
		return err
	}
	if err := os.Remove(expectedDirectory); err != nil {
		return err
	}
	return nil
}

type artifactDirectoryEntry struct{ name string }

func (entry artifactDirectoryEntry) Name() string         { return entry.name }
func (artifactDirectoryEntry) IsDir() bool                { return true }
func (artifactDirectoryEntry) Type() os.FileMode          { return os.ModeDir }
func (artifactDirectoryEntry) Info() (os.FileInfo, error) { return nil, errors.New("not implemented") }

// ArtifactModeRepair reports whether RepairInstalledArtifactModes changed the
// installed helper's modes, and the modes it found.
type ArtifactModeRepair struct {
	Repaired       bool
	FileModeBefore os.FileMode
	DirModeBefore  os.FileMode
}

// RepairInstalledArtifactModes gives the installed helper its read/execute-only
// mode and its directory its private mode back after a copy or restore that
// did not keep modes. It acts only on the helper the manifest names at its
// content-addressed path, and only while its bytes match the manifest digest.
// Anything else is left as it is for VerifyInstalledArtifact to refuse, which
// also hashes the helper again after a repair.
func RepairInstalledArtifactModes(dir string) (ArtifactModeRepair, error) {
	artifact, found, err := LoadInstalledArtifact(dir)
	if err != nil || !found {
		return ArtifactModeRepair{}, nil
	}
	artifactDir := filepath.Dir(artifact.Path)
	dirInfo, err := os.Lstat(artifactDir)
	if err != nil || !dirInfo.IsDir() {
		return ArtifactModeRepair{}, nil
	}
	info, err := os.Lstat(artifact.Path)
	if err != nil || !info.Mode().IsRegular() {
		return ArtifactModeRepair{}, nil
	}
	if info.Mode().Perm() == artifactFileMode && dirInfo.Mode().Perm() == artifactDirMode {
		return ArtifactModeRepair{}, nil
	}
	digest, err := fileSHA256(artifact.Path)
	if err != nil || digest != artifact.SHA256 {
		return ArtifactModeRepair{}, nil
	}
	if err := os.Chmod(artifact.Path, artifactFileMode); err != nil {
		return ArtifactModeRepair{}, fmt.Errorf("restore guard artifact mode: %w", err)
	}
	if err := os.Chmod(artifactDir, artifactDirMode); err != nil {
		return ArtifactModeRepair{}, fmt.Errorf("restore guard artifact directory mode: %w", err)
	}
	return ArtifactModeRepair{Repaired: true, FileModeBefore: info.Mode().Perm(), DirModeBefore: dirInfo.Mode().Perm()}, nil
}

// VerifyInstalledArtifact validates the exact executable selected by the
// manifest before a launchd install or CLI handoff trusts it.
func VerifyInstalledArtifact(dir string) (InstalledArtifact, error) {
	artifact, found, err := LoadInstalledArtifact(dir)
	if err != nil {
		return InstalledArtifact{}, err
	}
	if !found {
		return InstalledArtifact{}, errors.New("installed guard artifact is missing; run ndev session pressure monitor install")
	}
	info, err := os.Lstat(artifact.Path)
	if err != nil {
		return InstalledArtifact{}, fmt.Errorf("inspect installed guard artifact: %w", err)
	}
	if !info.Mode().IsRegular() {
		return InstalledArtifact{}, errors.New("installed guard artifact is not a regular file")
	}
	if info.Mode().Perm() != artifactFileMode {
		return InstalledArtifact{}, fmt.Errorf("installed guard artifact mode is %04o, want %04o", info.Mode().Perm(), artifactFileMode)
	}
	digest, err := fileSHA256(artifact.Path)
	if err != nil {
		return InstalledArtifact{}, fmt.Errorf("hash installed guard artifact: %w", err)
	}
	if digest != artifact.SHA256 {
		return InstalledArtifact{}, errors.New("installed guard artifact digest mismatch")
	}
	return artifact, nil
}

func currentExecutableSHA256() string {
	path, err := os.Executable()
	if err != nil {
		return ""
	}
	digest, err := fileSHA256(path)
	if err != nil {
		return ""
	}
	return digest
}
