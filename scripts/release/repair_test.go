package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nstranquist/session-pressure/internal/telemetry"
)

// releaseFixture is an installed release store with fake artifacts. Each
// artifact holds "recorded <name>", and release.json records those digests.
type releaseFixture struct {
	prefix, store, dir string
	m                  manifest
}

func newReleaseFixture(t *testing.T) releaseFixture {
	t.Helper()
	prefix := t.TempDir()
	store := filepath.Join(prefix, ".session-pressure-releases")
	rev := strings.Repeat("ab", 20)
	dir := filepath.Join(store, rev)
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	m := manifest{Revision: rev, OS: "darwin", Arch: "arm64", CGOEnabled: true, Files: map[string]string{}}
	for _, name := range names {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte("recorded "+name), 0755); err != nil {
			t.Fatal(err)
		}
		sum, err := digest(path)
		if err != nil {
			t.Fatal(err)
		}
		m.Files[name] = sum
	}
	if err := writeJSON(filepath.Join(dir, "release.json"), m); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(rev, filepath.Join(store, "current")); err != nil {
		t.Fatal(err)
	}
	return releaseFixture{prefix: prefix, store: store, dir: dir, m: m}
}

func (f releaseFixture) write(t *testing.T, name, content string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(f.dir, name), []byte(content), 0755); err != nil {
		t.Fatal(err)
	}
}

func (f releaseFixture) read(t *testing.T, name string) string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(f.dir, name))
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func (f releaseFixture) manifestBytes(t *testing.T) []byte {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(f.dir, "release.json"))
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

// repairEntries lists the repair-* receipts and kept-aside directories.
func (f releaseFixture) repairEntries(t *testing.T) []string {
	t.Helper()
	matches, err := filepath.Glob(filepath.Join(f.store, "repair-*"))
	if err != nil {
		t.Fatal(err)
	}
	return matches
}

// fakeRebuild writes every artifact with the recorded bytes, except the
// names in differ, which get other bytes.
func fakeRebuild(t *testing.T, calls *int, differ ...string) rebuildFunc {
	return func(repo, revision, platform, out string) (string, error) {
		*calls++
		if platform != "darwin/arm64" || revision != strings.Repeat("ab", 20) {
			t.Errorf("rebuild of %s for %s", revision, platform)
		}
		if err := os.MkdirAll(out, 0700); err != nil {
			return "", err
		}
		for _, name := range names {
			content := "recorded " + name
			for _, d := range differ {
				if d == name {
					content = "rebuilt by another toolchain " + name
				}
			}
			if err := os.WriteFile(filepath.Join(out, name), []byte(content), 0755); err != nil {
				return "", err
			}
		}
		return "fake build", nil
	}
}

func fileState(t *testing.T, r repairReport, name string) releaseFileState {
	t.Helper()
	for _, f := range r.Files {
		if f.Name == name {
			return f
		}
	}
	t.Fatalf("no state for %s in %+v", name, r.Files)
	return releaseFileState{}
}

func TestRepairCheckListsEachChangedFileAndChangesNothing(t *testing.T) {
	f := newReleaseFixture(t)
	r, err := repairActive(repairOptions{Prefix: f.prefix, Check: true}, nil)
	if err != nil || r.Outcome != repairClean || len(r.Files) != len(names) {
		t.Fatalf("clean release: %+v %v", r, err)
	}

	f.write(t, "session-pressure", "hand-copied from another host")
	if err := os.Chmod(filepath.Join(f.dir, "gocache-lru"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(f.dir, "gaterunner-fleet")); err != nil {
		t.Fatal(err)
	}
	r, err = repairActive(repairOptions{Prefix: f.prefix, Check: true}, nil)
	if err == nil || r.Outcome != repairMismatch || r.Mode != "check" {
		t.Fatalf("changed release passed the check: %+v %v", r, err)
	}
	if !strings.Contains(err.Error(), "3 of 6 files differ") {
		t.Fatalf("check error does not count the files: %v", err)
	}
	changed := fileState(t, r, "session-pressure")
	if changed.Status != fileChanged || changed.Found == "" || changed.Found == changed.Want {
		t.Fatalf("changed file not reported: %+v", changed)
	}
	if s := fileState(t, r, "gocache-lru").Status; s != fileNotExecutable {
		t.Fatalf("mode drift reported as %s", s)
	}
	if s := fileState(t, r, "gaterunner-fleet").Status; s != fileMissing {
		t.Fatalf("missing file reported as %s", s)
	}
	if s := fileState(t, r, "session-pressure-api").Status; s != fileOK {
		t.Fatalf("unchanged file reported as %s", s)
	}
	if got := f.read(t, "session-pressure"); got != "hand-copied from another host" {
		t.Fatalf("check changed a file: %q", got)
	}
	if entries := f.repairEntries(t); len(entries) != 0 {
		t.Fatalf("check wrote %v", entries)
	}
	var out bytes.Buffer
	printRepairReport(&out, r)
	if !strings.Contains(out.String(), "changed        session-pressure") || !strings.Contains(out.String(), "repair --prefix "+f.prefix) {
		t.Fatalf("check report does not name the file and the repair command:\n%s", out.String())
	}
}

func TestRepairRestoresRecordedBytesAndKeepsTheChangedFileAside(t *testing.T) {
	f := newReleaseFixture(t)
	f.write(t, "session-pressure", "hand-copied from another host")
	if err := os.Chmod(filepath.Join(f.dir, "gocache-lru"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(f.dir, "gaterunner-fleet")); err != nil {
		t.Fatal(err)
	}
	before := f.manifestBytes(t)
	calls := 0
	repo := t.TempDir()
	if out, err := exec.Command("git", "init", "--quiet", repo).CombinedOutput(); err != nil {
		t.Skipf("git unavailable: %v %s", err, out)
	}
	// The fixture revision is not a commit in the repo, so repair refuses
	// before it builds anything.
	r, err := repairActive(repairOptions{Prefix: f.prefix, Repo: repo}, fakeRebuild(t, &calls))
	var refusal *repairRefusal
	if !errors.As(err, &refusal) || refusal.Reason != "revision_not_in_repo" || calls != 0 {
		t.Fatalf("missing revision not refused: %+v %v calls=%d", r, err, calls)
	}

	r, err = repairActive(repairOptions{Prefix: f.prefix, Bundle: t.TempDir() + "/missing"}, nil)
	if !errors.As(err, &refusal) || refusal.Reason != "bundle_unreadable" {
		t.Fatalf("missing bundle not refused: %+v %v", r, err)
	}

	bundle := filepath.Join(t.TempDir(), "bundle")
	if _, err := fakeRebuild(t, &calls)("", f.m.Revision, "darwin/arm64", bundle); err != nil {
		t.Fatal(err)
	}
	r, err = repairActive(repairOptions{Prefix: f.prefix, Bundle: bundle}, nil)
	if err != nil || r.Outcome != repairRestored || r.Source != "bundle" {
		t.Fatalf("repair failed: %+v %v", r, err)
	}
	if r.RebuildMatched != len(names) || r.RebuildTotal != len(names) {
		t.Fatalf("rebuild match count %d/%d", r.RebuildMatched, r.RebuildTotal)
	}
	for _, name := range []string{"session-pressure", "gocache-lru", "gaterunner-fleet"} {
		if got := f.read(t, name); got != "recorded "+name {
			t.Fatalf("%s not restored: %q", name, got)
		}
		info, err := os.Stat(filepath.Join(f.dir, name))
		if err != nil || info.Mode().Perm() != 0755 {
			t.Fatalf("%s restored with mode %v %v", name, info.Mode(), err)
		}
		if !fileState(t, r, name).Restored {
			t.Fatalf("%s not reported as restored", name)
		}
	}
	if fileState(t, r, "session-pressure-api").Restored {
		t.Fatal("unchanged file was replaced")
	}

	kept := fileState(t, r, "session-pressure").KeptAside
	if filepath.Dir(filepath.Dir(kept)) != f.store || !strings.HasPrefix(filepath.Base(filepath.Dir(kept)), "repair-") {
		t.Fatalf("changed file kept at %q, not in a repair directory of the store", kept)
	}
	raw, err := os.ReadFile(kept)
	if err != nil || string(raw) != "hand-copied from another host" {
		t.Fatalf("changed file not kept aside: %q %v", raw, err)
	}
	if gone := fileState(t, r, "gaterunner-fleet").KeptAside; gone != "" {
		t.Fatalf("a missing file has nothing to keep, got %q", gone)
	}
	if !bytes.Equal(before, f.manifestBytes(t)) {
		t.Fatal("repair rewrote release.json")
	}
	var receipt repairReport
	rawReceipt, err := os.ReadFile(r.Receipt)
	if err == nil {
		err = json.Unmarshal(rawReceipt, &receipt)
	}
	if err != nil || receipt.Outcome != repairRestored || fileState(t, receipt, "session-pressure").KeptAside != kept {
		t.Fatalf("receipt %s: %+v %v", r.Receipt, receipt, err)
	}

	again, err := repairActive(repairOptions{Prefix: f.prefix, Check: true}, nil)
	if err != nil || again.Outcome != repairClean {
		t.Fatalf("release still differs after repair: %+v %v", again, err)
	}
	// Fake artifacts have no build information, so full verification still
	// stops there, but no longer at a file that repair could fix.
	var fileErr *releaseFileError
	if _, err := verifyActiveRelease(f.prefix, f.store, f.m.Revision); err == nil || errors.As(err, &fileErr) {
		t.Fatalf("restored release still has a file to repair: %v", err)
	}
}

func TestRepairRefusesARebuildThatDoesNotMatchAndChangesNothing(t *testing.T) {
	f := newReleaseFixture(t)
	f.write(t, "session-pressure", "hand-copied from another host")
	f.write(t, "session-pressure-helper", "hand-copied helper")
	before := f.manifestBytes(t)

	// The rebuild reproduces the helper but not the CLI: nothing is restored,
	// not even the helper.
	calls := 0
	bundle := filepath.Join(t.TempDir(), "bundle")
	if _, err := fakeRebuild(t, &calls, "session-pressure")("", f.m.Revision, "darwin/arm64", bundle); err != nil {
		t.Fatal(err)
	}
	var refusal *repairRefusal
	r, err := repairActive(repairOptions{Prefix: f.prefix, Bundle: bundle}, nil)
	if !errors.As(err, &refusal) || refusal.Reason != "rebuild_mismatch" || r.Outcome != repairRefused {
		t.Fatalf("mismatched rebuild not refused: %+v %v", r, err)
	}
	if !strings.Contains(err.Error(), "session-pressure (5 of 6 files match") || !strings.Contains(err.Error(), "nothing was changed") {
		t.Fatalf("refusal does not name the file and the match count: %v", err)
	}
	if got := f.read(t, "session-pressure"); got != "hand-copied from another host" {
		t.Fatalf("refused repair changed the CLI: %q", got)
	}
	if got := f.read(t, "session-pressure-helper"); got != "hand-copied helper" {
		t.Fatalf("refused repair restored the helper: %q", got)
	}
	if entries := f.repairEntries(t); len(entries) != 0 {
		t.Fatalf("refused repair wrote %v", entries)
	}
	if !bytes.Equal(before, f.manifestBytes(t)) {
		t.Fatal("refused repair rewrote release.json")
	}
	if matches, _ := filepath.Glob(filepath.Join(f.dir, ".repair-*")); len(matches) != 0 {
		t.Fatalf("refused repair left staged files %v", matches)
	}

	// A rebuild that fails is refused by name, with the command it ran.
	repo := t.TempDir()
	for _, args := range [][]string{{"init", "--quiet"}, {"commit", "--allow-empty", "--quiet", "-m", "recorded"}} {
		args = append([]string{"-C", repo, "-c", "user.name=test", "-c", "user.email=test@example.invalid", "-c", "commit.gpgsign=false"}, args...)
		if out, err := exec.Command("git", args...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
	}
	head, err := commandInDir(repo, "git", "rev-parse", "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	m := f.m
	m.Revision = head
	failed := repairReport{}
	_, cleanup, err := failed.candidateBundle(repairOptions{Repo: repo}, m, func(repo, revision, platform, out string) (string, error) {
		return "fake build", errors.New("compiler exited 1")
	})
	cleanup()
	if !errors.As(err, &refusal) || refusal.Reason != "rebuild_failed" || failed.BuildCommand != "fake build" || failed.Source != "clean_clone" {
		t.Fatalf("failed rebuild not refused by name: %+v %v", failed, err)
	}
}

func TestRepairRefusesWithoutAnActiveReleaseOrWhileTheStoreIsLocked(t *testing.T) {
	r, err := repairActive(repairOptions{Prefix: t.TempDir()}, nil)
	var refusal *repairRefusal
	if !errors.As(err, &refusal) || refusal.Reason != "no_active_release" || r.Outcome != repairRefused {
		t.Fatalf("empty prefix: %+v %v", r, err)
	}

	f := newReleaseFixture(t)
	f.write(t, "session-pressure", "hand-copied")
	unlock, err := lockReleaseStore(f.store)
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	r, err = repairActive(repairOptions{Prefix: f.prefix, Bundle: t.TempDir()}, nil)
	if !errors.As(err, &refusal) || refusal.Reason != "store_busy" {
		t.Fatalf("repair ran under a held install lock: %+v %v", r, err)
	}
	if got := f.read(t, "session-pressure"); got != "hand-copied" {
		t.Fatalf("busy repair changed the file: %q", got)
	}

	m := f.m
	m.Revision = strings.Repeat("cd", 20)
	if err := writeJSON(filepath.Join(f.dir, "release.json"), m); err != nil {
		t.Fatal(err)
	}
	r, err = repairActive(repairOptions{Prefix: f.prefix, Check: true}, nil)
	if !errors.As(err, &refusal) || refusal.Reason != "invalid_manifest" {
		t.Fatalf("manifest for another revision accepted: %+v %v", r, err)
	}
}

func TestPromoteDigestMismatchNamesTheRepairCommand(t *testing.T) {
	f := newReleaseFixture(t)
	f.write(t, "session-pressure", "hand-copied from another host")
	_, err := verifyActiveRelease(f.prefix, f.store, f.m.Revision)
	if err == nil {
		t.Fatal("changed active release verified")
	}
	for _, want := range []string{
		"verify active release: release digest mismatch: session-pressure",
		"go run ./scripts/release repair --check --prefix " + f.prefix,
		"go run ./scripts/release repair --prefix " + f.prefix,
	} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("error lacks %q: %v", want, err)
		}
	}
	var fileErr *releaseFileError
	if !errors.As(err, &fileErr) || fileErr.Name != "session-pressure" {
		t.Fatalf("error does not carry the file: %v", err)
	}

	m := f.m
	m.Files = map[string]string{"session-pressure": m.Files["session-pressure"]}
	if err := writeJSON(filepath.Join(f.dir, "release.json"), m); err != nil {
		t.Fatal(err)
	}
	fileErr = nil
	if _, err = verifyActiveRelease(f.prefix, f.store, f.m.Revision); err == nil || errors.As(err, &fileErr) || strings.Contains(err.Error(), "repair --prefix") {
		t.Fatalf("an invalid manifest is not a file repair can fix: %v", err)
	}
}

func TestRepairRebuildsWithTheRecordedRevisionsOwnBuild(t *testing.T) {
	if _, err := exec.LookPath("go"); err != nil {
		t.Skip("go not on PATH")
	}
	repo := t.TempDir()
	git := func(args ...string) string {
		t.Helper()
		out, err := exec.Command("git", append([]string{"-C", repo, "-c", "user.name=test", "-c", "user.email=test@example.invalid", "-c", "commit.gpgsign=false"}, args...)...).CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	builder := func(marker string) {
		t.Helper()
		src := `package main

import (
	"flag"
	"os"
	"path/filepath"
)

func main() {
	out := flag.String("out", "", "")
	platform := flag.String("platform", "", "")
	flag.CommandLine.Parse(os.Args[2:])
	os.MkdirAll(*out, 0700)
	os.WriteFile(filepath.Join(*out, "session-pressure"), []byte("` + marker + ` "+*platform), 0755)
}
`
		if err := os.MkdirAll(filepath.Join(repo, "scripts", "release"), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(repo, "scripts", "release", "main.go"), []byte(src), 0600); err != nil {
			t.Fatal(err)
		}
	}
	git("init", "--quiet")
	if err := os.WriteFile(filepath.Join(repo, "go.mod"), []byte("module fixture\n\ngo 1.22\n"), 0600); err != nil {
		t.Fatal(err)
	}
	builder("recorded build")
	git("add", "-A")
	git("commit", "--quiet", "-m", "recorded")
	recorded := git("rev-parse", "HEAD")
	builder("later build")
	git("commit", "--quiet", "-am", "later")

	out := filepath.Join(t.TempDir(), "bundle")
	command, err := rebuildFromCleanClone(repo, recorded, "darwin/arm64", out)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(filepath.Join(out, "session-pressure"))
	if err != nil || string(raw) != "recorded build darwin/arm64" {
		t.Fatalf("rebuild did not run the recorded revision's build: %q %v", raw, err)
	}
	if command != "go run ./scripts/release build --platform darwin/arm64" {
		t.Fatalf("build command %q", command)
	}
}

func TestRepairRecordsAContentFreeTelemetryEvent(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("SESSION_PRESSURE_TELEMETRY_DIR", dir)
	t.Setenv("NDEV_TELEMETRY", "on")
	f := newReleaseFixture(t)
	f.write(t, "session-pressure", "hand-copied from another host")
	bundle := filepath.Join(t.TempDir(), "bundle")
	calls := 0
	if _, err := fakeRebuild(t, &calls)("", f.m.Revision, "darwin/arm64", bundle); err != nil {
		t.Fatal(err)
	}
	stdout := os.Stdout
	devnull, err := os.OpenFile(os.DevNull, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	os.Stdout = devnull
	checkErr := repair([]string{"--prefix", f.prefix, "--check"})
	repairErr := repair([]string{"--prefix", f.prefix, "--bundle", bundle, "--json"})
	os.Stdout = stdout
	_ = devnull.Close()
	if checkErr == nil || repairErr != nil {
		t.Fatalf("check err %v, repair err %v", checkErr, repairErr)
	}

	rows, err := telemetry.ReadProductEventsRaw(filepath.Join(dir, telemetry.ProductSourceID))
	if err != nil {
		t.Fatal(err)
	}
	var got []telemetry.Event
	for _, raw := range rows {
		var e telemetry.Event
		if err := json.Unmarshal(raw, &e); err != nil {
			t.Fatal(err)
		}
		if e.Event == telemetry.ReleaseRepairEvent {
			got = append(got, e)
		}
		if bytes.Contains(raw, []byte(f.prefix)) || bytes.Contains(raw, []byte(f.m.Revision)) || bytes.Contains(raw, []byte("session-pressure-helper")) {
			t.Fatalf("event carries a path, revision or file name: %s", raw)
		}
	}
	if len(got) != 2 {
		t.Fatalf("want a check and a repair event, got %d", len(got))
	}
	check, restore := got[0], got[1]
	if check.Attrs["mode"] != "check" || check.Attrs["outcome"] != repairMismatch || *check.OK || check.Attrs["files_changed"] != float64(1) {
		t.Fatalf("check event %+v", check)
	}
	if restore.Attrs["mode"] != "repair" || restore.Attrs["outcome"] != repairRestored || !*restore.OK ||
		restore.Attrs["files_restored"] != float64(1) || restore.Attrs["files_kept_aside"] != float64(1) ||
		restore.Attrs["rebuild_source"] != "bundle" || restore.Attrs["rebuild_matched"] != float64(6) || restore.Attrs["reason_code"] != "none" {
		t.Fatalf("repair event %+v", restore)
	}
	if restore.Surface != "session-pressure-release" || restore.Source != telemetry.ProductSourceID {
		t.Fatalf("repair event source %s/%s", restore.Source, restore.Surface)
	}
}
