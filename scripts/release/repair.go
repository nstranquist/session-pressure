package main

import (
	"debug/buildinfo"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/nstranquist/session-pressure/internal/telemetry"
)

// File states that repair reports for each artifact of the active release.
const (
	fileOK            = "ok"
	fileChanged       = "changed"
	fileMissing       = "missing"
	fileNotRegular    = "not_regular"
	fileNotExecutable = "not_executable"
	fileUnreadable    = "unreadable"
)

// Outcomes of one check or repair.
const (
	repairClean    = "clean"
	repairMismatch = "mismatch"
	repairRestored = "restored"
	repairRefused  = "refused"
	repairFailed   = "failed"
)

type repairOptions struct {
	Prefix string
	Repo   string
	Bundle string
	Check  bool
}

type releaseFileState struct {
	Name      string `json:"name"`
	Status    string `json:"status"`
	Want      string `json:"want_sha256"`
	Found     string `json:"found_sha256,omitempty"`
	Rebuilt   string `json:"rebuilt_sha256,omitempty"`
	Restored  bool   `json:"restored,omitempty"`
	KeptAside string `json:"kept_aside,omitempty"`
}

type repairReport struct {
	Mode           string             `json:"mode"`
	Outcome        string             `json:"outcome"`
	Reason         string             `json:"reason,omitempty"`
	Detail         string             `json:"detail,omitempty"`
	Prefix         string             `json:"prefix"`
	Revision       string             `json:"revision,omitempty"`
	Files          []releaseFileState `json:"files"`
	Source         string             `json:"rebuild_source,omitempty"`
	BuildCommand   string             `json:"build_command,omitempty"`
	RebuildMatched int                `json:"rebuild_matched"`
	RebuildTotal   int                `json:"rebuild_total"`
	ReleaseGo      string             `json:"release_go_version,omitempty"`
	RebuildGo      string             `json:"rebuild_go_version,omitempty"`
	Receipt        string             `json:"receipt,omitempty"`
	CheckedAt      time.Time          `json:"checked_at"`
}

// repairRefusal is a repair that changed nothing, with a named reason.
type repairRefusal struct{ Reason, Detail string }

func (e *repairRefusal) Error() string {
	return "release repair refused (" + e.Reason + "): " + e.Detail
}

// rebuildFunc writes a release bundle of revision for platform into out,
// which does not exist yet, and returns the build command it ran.
type rebuildFunc func(repo, revision, platform, out string) (string, error)

func repair(args []string) error {
	started := time.Now()
	home, err := os.UserHomeDir()
	if err != nil {
		return err
	}
	f := flag.NewFlagSet("repair", flag.ContinueOnError)
	var opts repairOptions
	f.StringVar(&opts.Prefix, "prefix", filepath.Join(home, ".local", "bin"), "CLI install prefix whose active release to check")
	f.StringVar(&opts.Repo, "repo", "", "session-pressure source repository to rebuild the recorded revision from (default git toplevel)")
	f.StringVar(&opts.Bundle, "bundle", "", "rebuilt bundle of the recorded revision to restore from, instead of a local clean rebuild")
	f.BoolVar(&opts.Check, "check", false, "only list the active release files that differ from release.json")
	jsonOut := f.Bool("json", false, "emit the report as JSON")
	if err := f.Parse(args); err != nil {
		return err
	}
	if f.NArg() != 0 {
		return errors.New("unexpected arguments")
	}
	if opts.Check && (opts.Repo != "" || opts.Bundle != "") {
		return errors.New("--check only reads the release; drop --repo and --bundle")
	}
	if opts.Repo != "" && opts.Bundle != "" {
		return errors.New("use --repo to rebuild or --bundle to restore from a rebuilt bundle, not both")
	}
	report, err := repairActive(opts, rebuildFromCleanClone)
	recordRepair(report, started)
	if *jsonOut {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		if encErr := enc.Encode(report); encErr != nil {
			return errors.Join(err, encErr)
		}
		return err
	}
	printRepairReport(os.Stdout, report)
	return err
}

// repairActive checks the active release under opts.Prefix against its
// release.json. Unless opts.Check is set, it then restores each file that
// differs, but only from bytes whose digest equals the manifest's: a clean
// rebuild of the recorded revision, or opts.Bundle. It never writes the
// manifest, and it keeps every file it replaces under repair-<stamp>/ in the
// store.
func repairActive(opts repairOptions, rebuild rebuildFunc) (repairReport, error) {
	r := repairReport{Mode: "repair", CheckedAt: time.Now().UTC()}
	if opts.Check {
		r.Mode = "check"
	}
	err := r.run(opts, rebuild)
	return r, err
}

func (r *repairReport) run(opts repairOptions, rebuild rebuildFunc) error {
	prefix, err := filepath.Abs(opts.Prefix)
	if err != nil {
		return r.refuse("invalid_prefix", err.Error())
	}
	r.Prefix = prefix
	store := filepath.Join(prefix, ".session-pressure-releases")
	if _, err := os.Stat(store); err != nil {
		return r.refuse("no_active_release", fmt.Sprintf("no release store under %s: %v", prefix, err))
	}
	if !opts.Check {
		// Hold the install lock for the whole repair, so a promotion cannot
		// change the active release between the check and the restore.
		unlock, err := lockReleaseStore(store)
		if err != nil {
			return r.refuse("store_busy", err.Error())
		}
		defer unlock()
	}
	rev, err := readCLIAuthority(prefix)
	if err != nil {
		return r.refuse("invalid_authority", err.Error())
	}
	if rev == "none" {
		return r.refuse("no_active_release", "no current release link under "+store)
	}
	r.Revision = rev
	dir := filepath.Join(store, rev)
	m, err := readManifest(dir)
	if err != nil {
		return r.refuse("invalid_manifest", err.Error())
	}
	recorded, err := releaseNames(m, true)
	if err == nil && m.Revision != rev {
		err = fmt.Errorf("release.json names revision %s", m.Revision)
	}
	if err != nil {
		return r.refuse("invalid_manifest", err.Error())
	}
	r.Files = inspectRelease(dir, m, recorded)
	differ := r.differing()
	if len(differ) == 0 {
		r.Outcome = repairClean
		return nil
	}
	if opts.Check {
		r.Outcome = repairMismatch
		return fmt.Errorf("active release %s: %d of %d files differ from release.json (%s)", shortSHA(rev), len(differ), len(r.Files), strings.Join(differ, ", "))
	}

	candidate, cleanup, err := r.candidateBundle(opts, m, rebuild)
	defer cleanup()
	if err != nil {
		return err
	}
	var unmatched []string
	r.RebuildTotal = len(r.Files)
	for i := range r.Files {
		f := &r.Files[i]
		if sum, err := digest(filepath.Join(candidate, f.Name)); err == nil {
			f.Rebuilt = sum
		}
		if f.Rebuilt == f.Want {
			r.RebuildMatched++
		} else if f.Status != fileOK {
			unmatched = append(unmatched, f.Name)
		}
	}
	r.ReleaseGo, r.RebuildGo = goVersions(dir, candidate, r.Files)
	if len(unmatched) > 0 {
		return r.refuse("rebuild_mismatch", r.mismatchDetail(unmatched))
	}

	stamp := time.Now().UTC().Format("20060102T150405.000000000Z")
	restoreErr := restoreReleaseFiles(store, dir, candidate, stamp, r.Files)
	if restoreErr == nil {
		for _, f := range inspectRelease(dir, m, recorded) {
			if f.Status != fileOK {
				restoreErr = fmt.Errorf("%s is %s after the restore", f.Name, f.Status)
				r.Reason = "post_verify_failed"
				break
			}
		}
	} else {
		r.Reason = "restore_failed"
	}
	if restoreErr != nil {
		r.Outcome, r.Detail = repairFailed, restoreErr.Error()
	} else {
		r.Outcome = repairRestored
	}
	if r.changedFiles() {
		receipt := filepath.Join(store, "repair-"+stamp+".json")
		if err := writeJSON(receipt, r); err != nil {
			restoreErr = errors.Join(restoreErr, fmt.Errorf("write repair receipt: %w", err))
		} else {
			r.Receipt = receipt
		}
	}
	if restoreErr != nil {
		return fmt.Errorf("release repair failed (%s): %w", firstStringOr(r.Reason, "receipt"), restoreErr)
	}
	return nil
}

// candidateBundle returns a directory that holds a rebuilt bundle of the active
// revision, and a cleanup for any temporary directory it made.
func (r *repairReport) candidateBundle(opts repairOptions, m manifest, rebuild rebuildFunc) (string, func(), error) {
	noop := func() {}
	if opts.Bundle != "" {
		r.Source = "bundle"
		bundle, err := filepath.Abs(opts.Bundle)
		if err == nil {
			_, err = os.Stat(bundle)
		}
		if err != nil {
			return "", noop, r.refuse("bundle_unreadable", err.Error())
		}
		return bundle, noop, nil
	}
	r.Source = "clean_clone"
	repo, err := sourceRepository(opts.Repo)
	if err != nil {
		return "", noop, r.refuse("source_unavailable", err.Error())
	}
	if _, err := commandInDir(repo, "git", "cat-file", "-e", m.Revision+"^{commit}"); err != nil {
		return "", noop, r.refuse("revision_not_in_repo", fmt.Sprintf("%s has no commit %s; fetch it, then run repair again", repo, m.Revision))
	}
	work, err := os.MkdirTemp("", "session-pressure-repair-*")
	if err != nil {
		return "", noop, r.refuse("rebuild_failed", err.Error())
	}
	cleanup := func() { _ = os.RemoveAll(work) }
	out := filepath.Join(work, "bundle")
	r.BuildCommand, err = rebuild(repo, m.Revision, m.OS+"/"+m.Arch, out)
	if err != nil {
		return "", cleanup, r.refuse("rebuild_failed", err.Error())
	}
	return out, cleanup, nil
}

func (r *repairReport) refuse(reason, detail string) error {
	r.Outcome, r.Reason, r.Detail = repairRefused, reason, detail
	return &repairRefusal{reason, detail}
}

func (r *repairReport) differing() []string {
	var out []string
	for _, f := range r.Files {
		if f.Status != fileOK {
			out = append(out, f.Name)
		}
	}
	return out
}

func (r *repairReport) changedFiles() bool {
	for _, f := range r.Files {
		if f.Restored || f.KeptAside != "" {
			return true
		}
	}
	return false
}

func (r *repairReport) mismatchDetail(unmatched []string) string {
	what := "the rebuild"
	if r.Source == "bundle" {
		what = "the bundle"
	}
	detail := fmt.Sprintf("%s does not reproduce the recorded bytes of %s (%d of %d files match release.json)", what, strings.Join(unmatched, ", "), r.RebuildMatched, r.RebuildTotal)
	switch {
	case r.ReleaseGo != "" && r.RebuildGo != "" && r.ReleaseGo != r.RebuildGo:
		detail += fmt.Sprintf("; the release was built with %s and the rebuild with %s", r.ReleaseGo, r.RebuildGo)
	case r.ReleaseGo != "" && r.ReleaseGo == r.RebuildGo:
		detail += fmt.Sprintf("; both used %s, so look for a C compiler, SDK or build flag change", r.RebuildGo)
	}
	return detail + ". Rebuild with the toolchain that built the release and pass the result as --bundle; nothing was changed"
}

// inspectRelease compares each recorded artifact in dir with the manifest.
func inspectRelease(dir string, m manifest, recorded []string) []releaseFileState {
	out := make([]releaseFileState, 0, len(recorded))
	for _, name := range recorded {
		s := releaseFileState{Name: name, Status: fileOK, Want: m.Files[name]}
		path := filepath.Join(dir, name)
		info, err := os.Lstat(path)
		switch {
		case errors.Is(err, os.ErrNotExist):
			s.Status = fileMissing
		case err != nil:
			s.Status = fileUnreadable
		case !info.Mode().IsRegular():
			s.Status = fileNotRegular
		default:
			sum, err := digest(path)
			switch {
			case err != nil:
				s.Status = fileUnreadable
			case sum != s.Want:
				s.Status, s.Found = fileChanged, sum
			case info.Mode().Perm()&0111 == 0:
				s.Status, s.Found = fileNotExecutable, sum
			}
		}
		out = append(out, s)
	}
	return out
}

// restoreReleaseFiles puts the candidate's bytes in place of each file that
// differs. Every copy is staged and checked against the manifest digest
// before the first change. A regular changed file keeps its bytes under a
// hard link in repair-<stamp>/, so the release name is replaced in one
// rename and never goes missing; anything else is moved there first.
func restoreReleaseFiles(store, dir, candidate, stamp string, files []releaseFileState) error {
	staged := map[string]string{}
	defer func() {
		for _, temp := range staged {
			_ = os.Remove(temp)
		}
	}()
	for _, f := range files {
		if f.Status == fileOK {
			continue
		}
		temp, err := stageReleaseFile(filepath.Join(candidate, f.Name), dir, f.Name, f.Want)
		if err != nil {
			return err
		}
		staged[f.Name] = temp
	}
	aside := filepath.Join(store, "repair-"+stamp)
	if err := os.Mkdir(aside, 0700); err != nil {
		return err
	}
	defer os.Remove(aside) // removes it only when no file was kept aside
	for i := range files {
		f := &files[i]
		temp, ok := staged[f.Name]
		if !ok {
			continue
		}
		path := filepath.Join(dir, f.Name)
		kept := filepath.Join(aside, f.Name)
		info, err := os.Lstat(path)
		switch {
		case errors.Is(err, os.ErrNotExist):
			err = os.Rename(temp, path)
		case err != nil:
		case info.Mode().IsRegular() && os.Link(path, kept) == nil:
			f.KeptAside = kept
			if err = os.Rename(temp, path); err != nil {
				_ = os.Remove(kept)
				f.KeptAside = ""
			}
		default:
			if err = os.Rename(path, kept); err == nil {
				f.KeptAside = kept
				if err = os.Rename(temp, path); err != nil && os.Rename(kept, path) == nil {
					f.KeptAside = ""
				}
			}
		}
		if err != nil {
			return errors.Join(fmt.Errorf("restore %s: %w", f.Name, err), syncDir(dir), syncDir(aside))
		}
		delete(staged, f.Name)
		f.Restored = true
	}
	return errors.Join(syncDir(dir), syncDir(aside))
}

// stageReleaseFile copies from into a temporary file in dir and returns its
// path once its digest equals want.
func stageReleaseFile(from, dir, name, want string) (string, error) {
	in, err := os.Open(from)
	if err != nil {
		return "", err
	}
	defer in.Close()
	out, err := os.CreateTemp(dir, ".repair-"+name+"-")
	if err != nil {
		return "", err
	}
	_, err = io.Copy(out, in)
	if err == nil {
		err = out.Chmod(0755)
	}
	if err == nil {
		err = out.Sync()
	}
	if err = errors.Join(err, out.Close()); err == nil {
		var sum string
		if sum, err = digest(out.Name()); err == nil && sum != want {
			err = fmt.Errorf("staged copy of %s does not match release.json", name)
		}
	}
	if err != nil {
		_ = os.Remove(out.Name())
		return "", err
	}
	return out.Name(), nil
}

// goVersions reads the Go version of a release file that still matches the
// manifest and of a rebuilt file, for the refusal message. Either is empty
// when no such file has build information.
func goVersions(dir, candidate string, files []releaseFileState) (release, rebuilt string) {
	for _, f := range files {
		if release == "" && f.Status == fileOK {
			if bi, err := buildinfo.ReadFile(filepath.Join(dir, f.Name)); err == nil {
				release = bi.GoVersion
			}
		}
		if rebuilt == "" && f.Rebuilt != "" {
			if bi, err := buildinfo.ReadFile(filepath.Join(candidate, f.Name)); err == nil {
				rebuilt = bi.GoVersion
			}
		}
	}
	return release, rebuilt
}

func sourceRepository(repo string) (string, error) {
	if strings.TrimSpace(repo) == "" {
		return command("git", "rev-parse", "--show-toplevel")
	}
	abs, err := filepath.Abs(repo)
	if err != nil {
		return "", err
	}
	return commandInDir(abs, "git", "rev-parse", "--show-toplevel")
}

// rebuildFromCleanClone clones revision into a clean checkout next to out
// and runs that revision's own release build, so the build arguments are the
// ones that made the release.
func rebuildFromCleanClone(repo, revision, platform, out string) (string, error) {
	src := filepath.Join(filepath.Dir(out), "src")
	if err := cloneCleanRevision(repo, revision, src); err != nil {
		return "", err
	}
	build := "go run ./scripts/release build --platform " + platform
	c := exec.Command("go", "run", "./scripts/release", "build", "--platform", platform, "--out", out)
	c.Dir = src
	c.Env = append(os.Environ(), "GOWORK=off")
	raw, err := c.CombinedOutput()
	if err != nil {
		return build, fmt.Errorf("%s at %s: %w: %s", build, shortSHA(revision), err, tailText(raw, 1500))
	}
	return build, nil
}

func tailText(raw []byte, limit int) string {
	text := strings.TrimSpace(string(raw))
	if len(text) > limit {
		text = "..." + text[len(text)-limit:]
	}
	return text
}

// repairHint names the commands that list and restore the files of an
// active release that differ from its manifest.
func repairHint(prefix string) string {
	p := shellWord(prefix)
	return fmt.Sprintf("from the source checkout, run \"go run ./scripts/release repair --check --prefix %s\" to list the files that differ, then \"go run ./scripts/release repair --prefix %s\" to restore their recorded bytes from a clean rebuild", p, p)
}

func shellWord(s string) string {
	if s != "" && strings.Trim(s, "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789/._-+") == "" {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

func printRepairReport(w io.Writer, r repairReport) {
	if r.Revision == "" {
		return
	}
	total, differ := len(r.Files), r.differing()
	if len(r.Files) == 0 {
		fmt.Fprintf(w, "release %s under %s\n", shortSHA(r.Revision), r.Prefix)
	} else if len(differ) == 0 {
		fmt.Fprintf(w, "release %s under %s: all %d files match release.json\n", shortSHA(r.Revision), r.Prefix, total)
	} else {
		fmt.Fprintf(w, "release %s under %s: %d of %d files differ from release.json\n", shortSHA(r.Revision), r.Prefix, len(differ), total)
	}
	for _, f := range r.Files {
		if f.Status == fileOK {
			continue
		}
		line := fmt.Sprintf("  %-14s %-24s want %s", f.Status, f.Name, shortSHA(f.Want))
		if f.Found != "" {
			line += " found " + shortSHA(f.Found)
		}
		fmt.Fprintln(w, line)
	}
	if r.Source != "" && r.RebuildTotal > 0 {
		from := "a clean clone"
		if r.Source == "bundle" {
			from = "the bundle"
		}
		fmt.Fprintf(w, "rebuilt from %s: %d of %d files match release.json\n", from, r.RebuildMatched, r.RebuildTotal)
	}
	for _, f := range r.Files {
		if f.Restored {
			line := fmt.Sprintf("  restored %s (sha256 %s)", f.Name, shortSHA(f.Want))
			if f.KeptAside != "" {
				line += "; the changed file is kept at " + f.KeptAside
			}
			fmt.Fprintln(w, line)
		}
	}
	if r.Receipt != "" {
		fmt.Fprintln(w, "receipt", r.Receipt)
	}
	if r.Outcome == repairMismatch {
		fmt.Fprintf(w, "restore the recorded bytes: go run ./scripts/release repair --prefix %s (from the source checkout)\n", shellWord(r.Prefix))
	}
}

// recordRepair writes the session.pressure.release_repair event: closed
// labels and counts only, no paths, names or digests.
func recordRepair(r repairReport, started time.Time) {
	counts := map[string]int{}
	restored, kept := 0, 0
	for _, f := range r.Files {
		counts[f.Status]++
		if f.Restored {
			restored++
		}
		if f.KeptAside != "" {
			kept++
		}
	}
	toolchain := "unknown"
	if r.ReleaseGo != "" && r.RebuildGo != "" {
		toolchain = "differs"
		if r.ReleaseGo == r.RebuildGo {
			toolchain = "same"
		}
	}
	attrs := map[string]any{
		"mode":                 r.Mode,
		"outcome":              firstStringOr(r.Outcome, repairFailed),
		"reason_code":          firstStringOr(r.Reason, "none"),
		"files_total":          len(r.Files),
		"files_changed":        counts[fileChanged],
		"files_missing":        counts[fileMissing],
		"files_not_regular":    counts[fileNotRegular],
		"files_not_executable": counts[fileNotExecutable],
		"files_unreadable":     counts[fileUnreadable],
		"files_restored":       restored,
		"files_kept_aside":     kept,
		"rebuild_source":       firstStringOr(r.Source, "none"),
		"rebuild_matched":      r.RebuildMatched,
		"rebuild_total":        r.RebuildTotal,
		"toolchain":            toolchain,
	}
	ok := r.Outcome == repairClean || r.Outcome == repairRestored
	if err := telemetry.RecordReleaseEvent(telemetry.ReleaseRepairEvent, started, ok, attrs); err != nil {
		fmt.Fprintf(os.Stderr, "release repair: telemetry event not recorded: %v\n", err)
	}
}
