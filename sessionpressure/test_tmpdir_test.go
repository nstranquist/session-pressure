package sessionpressure

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// fakeTestVolume is a TestVolume whose RAM disks and mount checks are in
// memory. Calls name generation N > 0 as "create-N" and "detach-N".
type fakeTestVolume struct {
	*TestVolume
	mu          sync.Mutex
	mounts      map[string]bool
	calls       []string
	createErr   error
	detachErr   error
	mountOnly   bool // create succeeds but the mount never appears
	resident    int64
	residentAt  map[string]int64 // per mount point; resident otherwise
	residentErr error
	creates     int
}

func newFakeTestVolume(t *testing.T) *fakeTestVolume {
	t.Helper()
	fake := &fakeTestVolume{mounts: map[string]bool{}, residentAt: map[string]int64{}}
	fake.TestVolume = &TestVolume{
		Dir: t.TempDir(), MountPoint: filepath.Join(t.TempDir(), "mount"),
		LockTimeout: 2 * time.Second, ReclaimBytes: 100 << 20, StaleLease: time.Hour, Now: time.Now,
		Create: func(_ context.Context, mountPoint string) error {
			fake.mu.Lock()
			defer fake.mu.Unlock()
			label, ok := fake.generationLabel(mountPoint)
			if !ok {
				return errors.New("create at the wrong mount point " + mountPoint)
			}
			fake.calls = append(fake.calls, "create"+label)
			fake.creates++
			if fake.createErr != nil {
				return fake.createErr
			}
			if !fake.mountOnly {
				fake.mounts[mountPoint] = true
			}
			return nil
		},
		Detach: func(_ context.Context, mountPoint string) error {
			fake.mu.Lock()
			defer fake.mu.Unlock()
			label, _ := fake.generationLabel(mountPoint)
			fake.calls = append(fake.calls, "detach"+label)
			if fake.detachErr != nil {
				return fake.detachErr
			}
			fake.mounts[mountPoint] = false
			return nil
		},
		Mounted: func(mountPoint string) bool {
			fake.mu.Lock()
			defer fake.mu.Unlock()
			return fake.mounts[mountPoint]
		},
		Resident: func(mountPoint string) (int64, error) {
			fake.mu.Lock()
			defer fake.mu.Unlock()
			if size, ok := fake.residentAt[mountPoint]; ok {
				return size, fake.residentErr
			}
			return fake.resident, fake.residentErr
		},
	}
	return fake
}

// generationLabel is "" for generation 0 and "-N" for generation N.
func (fake *fakeTestVolume) generationLabel(mountPoint string) (string, bool) {
	if mountPoint == fake.MountPoint {
		return "", true
	}
	rest, ok := strings.CutPrefix(mountPoint, fake.MountPoint+"-")
	if _, err := strconv.ParseInt(rest, 10, 64); !ok || err != nil {
		return "", false
	}
	return "-" + rest, true
}

func (fake *fakeTestVolume) setMounted(mountPoint string, mounted bool) {
	fake.mu.Lock()
	defer fake.mu.Unlock()
	fake.mounts[mountPoint] = mounted
}

func (fake *fakeTestVolume) callList() string {
	fake.mu.Lock()
	defer fake.mu.Unlock()
	return strings.Join(fake.calls, ",")
}

// Generation 0 paths, for the tests from before generations.
func (volume *TestVolume) mountPoint() string           { return volume.mountPointFor(0) }
func (volume *TestVolume) lockPath() string             { return volume.lockPathFor(0) }
func (volume *TestVolume) ownerPath(name string) string { return volume.ownerPathFor(0, name) }

func TestTestTmpdirDecision(t *testing.T) {
	userTemp := "TMPDIR=/var/folders/zz/abcdefghijklmnopqrstuvwx0000gn/T/"
	for _, tc := range []struct {
		name      string
		class     WorkClass
		mode      string
		environ   []string
		placement TestTmpdirPlacement
		reason    string
		applies   bool
	}{
		{"build is not a test lease", WorkClassBuild, "", []string{userTemp}, "", "", false},
		{"default user temp", WorkClassTest, "", []string{userTemp}, TestTmpdirIsolated, "", true},
		{"express test", WorkClassExpressTest, "", []string{userTemp}, TestTmpdirIsolated, "", true},
		{"unset TMPDIR", WorkClassTest, "", nil, TestTmpdirIsolated, "", true},
		{"private tmp", WorkClassTest, TestTmpdirModeVolume, []string{"TMPDIR=/private/tmp/"}, TestTmpdirIsolated, "", true},
		{"explicit volume env", WorkClassTest, "", []string{TestTmpdirEnv + "=volume", "TMPDIR=/tmp"}, TestTmpdirIsolated, "", true},
		{"policy inherit", WorkClassTest, TestTmpdirModeInherit, []string{userTemp}, TestTmpdirOff, TestTmpdirReasonPolicy, true},
		{"env inherit", WorkClassTest, "", []string{TestTmpdirEnv + "=inherit", userTemp}, TestTmpdirOff, TestTmpdirReasonEnv, true},
		{"caller TMPDIR", WorkClassTest, "", []string{"TMPDIR=/Users/me/tmp"}, TestTmpdirCaller, TestTmpdirReasonCallerTmpdir, true},
		{"nested user temp of another user", WorkClassTest, "", []string{"TMPDIR=/var/folders/aa/bb/T/x"}, TestTmpdirCaller, TestTmpdirReasonCallerTmpdir, true},
		{"caller GOTMPDIR", WorkClassTest, "", []string{userTemp, "GOTMPDIR=/Volumes/build"}, TestTmpdirCaller, TestTmpdirReasonCallerGotmpdir, true},
		{"caller TMPDIR wins over caller GOTMPDIR", WorkClassTest, "", []string{"TMPDIR=/Users/me/tmp", "GOTMPDIR=/Volumes/build"}, TestTmpdirCaller, TestTmpdirReasonCallerTmpdir, true},
		{"system GOTMPDIR", WorkClassExpressTest, "", []string{userTemp, "GOTMPDIR=/private/tmp/"}, TestTmpdirIsolated, "", true},
		{"empty GOTMPDIR", WorkClassTest, "", []string{userTemp, "GOTMPDIR="}, TestTmpdirIsolated, "", true},
		{"env inherit wins over caller GOTMPDIR", WorkClassTest, "", []string{TestTmpdirEnv + "=inherit", "GOTMPDIR=/Volumes/build"}, TestTmpdirOff, TestTmpdirReasonEnv, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			placement, reason, applies := testTmpdirDecision(tc.class, tc.mode, tc.environ)
			if placement != tc.placement || reason != tc.reason || applies != tc.applies {
				t.Fatalf("got %q/%q/%v, want %q/%q/%v", placement, reason, applies, tc.placement, tc.reason, tc.applies)
			}
		})
	}
}

func TestTestVolumeAcquireCreatesSharesAndReclaims(t *testing.T) {
	fake := newFakeTestVolume(t)
	first, reason, err := fake.Acquire(context.Background(), "op1")
	if err != nil || reason != TestTmpdirReasonCreated {
		t.Fatalf("first acquire reason=%q err=%v", reason, err)
	}
	if want := filepath.Join(fake.mountPoint(), "op1"); first.Dir != want {
		t.Fatalf("lease dir %q, want %q", first.Dir, want)
	}
	if info, err := os.Stat(first.Dir); err != nil || !info.IsDir() || info.Mode().Perm() != 0o700 {
		t.Fatalf("lease dir: %v %v", info, err)
	}
	second, reason, err := fake.Acquire(context.Background(), "op2")
	if err != nil || reason != TestTmpdirReasonMounted {
		t.Fatalf("second acquire reason=%q err=%v", reason, err)
	}
	if calls := fake.callList(); calls != "create" {
		t.Fatalf("volume calls %q, want one create", calls)
	}
	// Over the reclaim size, but another lease still holds the volume.
	fake.resident = 200 << 20
	reclaim, err := second.Release(false)
	if err != nil || reclaim.Ran || reclaim.Reason() != "" {
		t.Fatalf("release with a lease still held: %+v %v", reclaim, err)
	}
	if _, err := os.Stat(second.Dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("released lease dir still exists: %v", err)
	}
	reclaim, err = first.Release(false)
	if err != nil || !reclaim.Ran || !reclaim.Detached || reclaim.ResidentMB != 200 || reclaim.Reason() != TestVolumeReclaimOverCap {
		t.Fatalf("last release: %+v %v", reclaim, err)
	}
	if calls := fake.callList(); calls != "create,detach" {
		t.Fatalf("volume calls %q", calls)
	}
	// The next lease creates a new RAM disk; a small one is kept.
	third, reason, err := fake.Acquire(context.Background(), "op3")
	if err != nil || reason != TestTmpdirReasonCreated {
		t.Fatalf("acquire after reclaim reason=%q err=%v", reason, err)
	}
	fake.resident = 100 << 20
	if reclaim, err := third.Release(false); err != nil || !reclaim.Ran || reclaim.Detached || reclaim.Reason() != TestVolumeReclaimKept {
		t.Fatalf("a RAM disk at the cap was detached: %+v %v", reclaim, err)
	}
}

func TestTestVolumeReclaimUnderMemoryPressureAndFailures(t *testing.T) {
	acquire := func(t *testing.T, fake *fakeTestVolume) *TestTmpdirLease {
		t.Helper()
		lease, _, err := fake.Acquire(context.Background(), "op")
		if err != nil {
			t.Fatal(err)
		}
		return lease
	}
	t.Run("memory pressure detaches a small disk", func(t *testing.T) {
		fake := newFakeTestVolume(t)
		fake.resident = 1 << 20
		reclaim, err := acquire(t, fake).Release(true)
		if err != nil || !reclaim.Detached || reclaim.Reason() != TestVolumeReclaimMemoryPressure {
			t.Fatalf("%+v %v", reclaim, err)
		}
	})
	t.Run("unknown size is kept", func(t *testing.T) {
		fake := newFakeTestVolume(t)
		fake.residentErr = errors.New("no process")
		reclaim, err := acquire(t, fake).Release(false)
		if err == nil || reclaim.Detached || reclaim.Reason() != TestVolumeReclaimKept {
			t.Fatalf("%+v %v", reclaim, err)
		}
	})
	t.Run("unknown size under memory pressure is detached", func(t *testing.T) {
		fake := newFakeTestVolume(t)
		fake.residentErr = errors.New("no process")
		reclaim, _ := acquire(t, fake).Release(true)
		if !reclaim.Detached || reclaim.Reason() != TestVolumeReclaimMemoryPressure {
			t.Fatalf("%+v", reclaim)
		}
	})
	t.Run("detach failure", func(t *testing.T) {
		fake := newFakeTestVolume(t)
		fake.resident = 200 << 20
		fake.detachErr = errors.New("resource busy")
		reclaim, err := acquire(t, fake).Release(false)
		if err == nil || reclaim.Detached || !reclaim.DetachFailed || reclaim.Reason() != TestVolumeReclaimDetachFailed {
			t.Fatalf("%+v %v", reclaim, err)
		}
	})
	t.Run("not mounted runs no reclaim", func(t *testing.T) {
		fake := newFakeTestVolume(t)
		lease := acquire(t, fake)
		fake.setMounted(fake.mountPoint(), false)
		reclaim, err := lease.Release(true)
		if err != nil || reclaim.Ran || reclaim.Reason() != "" || fake.callList() != "create" {
			t.Fatalf("%+v %v calls %q", reclaim, err, fake.callList())
		}
	})
}

func TestTestVolumeReclaimSweepsOnlyStaleLeaseDirs(t *testing.T) {
	fake := newFakeTestVolume(t)
	lease, _, err := fake.Acquire(context.Background(), "live")
	if err != nil {
		t.Fatal(err)
	}
	stale := filepath.Join(fake.mountPoint(), "0123456789ab")
	fresh := filepath.Join(fake.mountPoint(), "ba9876543210")
	system := filepath.Join(fake.mountPoint(), ".fseventsd")
	for _, dir := range []string{stale, fresh, system} {
		if err := os.MkdirAll(filepath.Join(dir, "child"), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	old := time.Now().Add(-2 * time.Hour)
	for _, dir := range []string{stale, system} {
		if err := os.Chtimes(dir, old, old); err != nil {
			t.Fatal(err)
		}
	}
	reclaim, err := lease.Release(false)
	if err != nil || reclaim.SweptDirs != 1 || reclaim.Detached || reclaim.Reason() != TestVolumeReclaimStaleDirs {
		t.Fatalf("reclaim %+v %v", reclaim, err)
	}
	if _, err := os.Stat(stale); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("stale dir kept: %v", err)
	}
	if _, err := os.Stat(fresh); err != nil {
		t.Fatalf("fresh dir of a killed run removed early: %v", err)
	}
	if _, err := os.Stat(system); err != nil {
		t.Fatalf("a file system entry on the volume root was swept: %v", err)
	}
}

func TestTestVolumeFailuresCarryClosedReasons(t *testing.T) {
	t.Run("create", func(t *testing.T) {
		fake := newFakeTestVolume(t)
		fake.createErr = errors.New("no memory")
		if _, reason, err := fake.Acquire(context.Background(), "op"); err == nil || reason != TestTmpdirReasonCreateFailed {
			t.Fatalf("reason=%q err=%v", reason, err)
		}
		if fake.creates != 1 {
			t.Fatalf("a failed create was retried %d times", fake.creates)
		}
	})
	t.Run("never mounted", func(t *testing.T) {
		fake := newFakeTestVolume(t)
		fake.mountOnly = true
		if _, reason, err := fake.Acquire(context.Background(), "op"); err == nil || reason != TestTmpdirReasonNotMounted {
			t.Fatalf("reason=%q err=%v", reason, err)
		}
		if fake.creates != testVolumeAttempts {
			t.Fatalf("create ran %d times, want %d", fake.creates, testVolumeAttempts)
		}
		// No lease directory may land on the bare mount point directory.
		if entries, err := os.ReadDir(fake.mountPoint()); err != nil || len(entries) != 0 {
			t.Fatalf("lease dir on an unmounted mount point: %v %v", entries, err)
		}
	})
	t.Run("lock timeout", func(t *testing.T) {
		fake := newFakeTestVolume(t)
		fake.LockTimeout = 100 * time.Millisecond
		if err := os.MkdirAll(fake.Dir, 0o700); err != nil {
			t.Fatal(err)
		}
		holder, err := os.OpenFile(fake.lockPath(), os.O_CREATE|os.O_RDWR, 0o600)
		if err != nil {
			t.Fatal(err)
		}
		defer holder.Close()
		if err := unix.Flock(int(holder.Fd()), unix.LOCK_EX); err != nil {
			t.Fatal(err)
		}
		started := time.Now()
		if _, reason, err := fake.Acquire(context.Background(), "op"); err == nil || reason != TestTmpdirReasonLockTimeout {
			t.Fatalf("reason=%q err=%v", reason, err)
		}
		if waited := time.Since(started); waited > 2*time.Second {
			t.Fatalf("lock wait %s ignored the timeout", waited)
		}
	})
}

func TestTestVolumeRefusesALinkedMountPoint(t *testing.T) {
	fake := newFakeTestVolume(t)
	target := t.TempDir()
	if err := os.Symlink(target, fake.MountPoint); err != nil {
		t.Fatal(err)
	}
	if _, reason, err := fake.Acquire(context.Background(), "op"); err == nil || reason != TestTmpdirReasonUnsafeMount {
		t.Fatalf("reason=%q err=%v", reason, err)
	}
	if calls := fake.callList(); calls != "" {
		t.Fatalf("the volume was touched on an unsafe mount point: %q", calls)
	}
}

func TestLeaseNameIsShort(t *testing.T) {
	id := strings.Repeat("ab", 16)
	if got := leaseName(id); got != "abababababab" || !leaseDirName.MatchString(got) {
		t.Fatalf("lease name %q", got)
	}
	// The default lease path stays shorter than the macOS user TMPDIR.
	if path := filepath.Join("/private/tmp/pressure-tests-501", leaseName(id)); len(path) > len("/var/folders/zz/abcdefghijklmnopqrstuvwx0000gn/T/") {
		t.Fatalf("lease path %q is longer than the system TMPDIR", path)
	}
}

func TestPrepareTestTmpdirPointsTMPDIRAtTheLease(t *testing.T) {
	fake := newFakeTestVolume(t)
	var reports []TestTmpdirReport
	coordinator := NewWorkCoordinator(t.TempDir(), testWorkLimits()).WithTestVolume(fake.TestVolume, func(report TestTmpdirReport) {
		reports = append(reports, report)
	})
	base := []string{"HOME=/h", "TMPDIR=/private/tmp/"}
	var stderr bytes.Buffer
	setup := prepareTestTmpdir(coordinator, WorkClassTest, "op", base, &stderr)
	tmpdir, _ := environValue(setup.environment, "TMPDIR")
	if setup.placement != TestTmpdirIsolated || setup.reason != TestTmpdirReasonCreated || tmpdir != filepath.Join(fake.mountPoint(), "op") {
		t.Fatalf("setup %+v TMPDIR=%q", setup, tmpdir)
	}
	joined := strings.Join(setup.environment, "\n")
	if strings.Count(joined, "TMPDIR=") != 1 || strings.Contains(joined, "GOTMPDIR") {
		t.Fatalf("want one TMPDIR and no GOTMPDIR: %v", setup.environment)
	}
	setup.release(coordinator, &stderr)
	if len(reports) != 2 || reports[0].Action != TestTmpdirActionLease || reports[0].Placement != TestTmpdirIsolated ||
		reports[1].Action != TestTmpdirActionReclaim || reports[1].Reason != TestVolumeReclaimKept {
		t.Fatalf("reports %+v", reports)
	}

	// A caller TMPDIR is kept and the volume is not touched.
	fake2 := newFakeTestVolume(t)
	coordinator.TestVolume = fake2.TestVolume
	callerEnv := []string{"TMPDIR=/Users/me/tmp"}
	setup = prepareTestTmpdir(coordinator, WorkClassTest, "op", callerEnv, &stderr)
	if setup.placement != TestTmpdirCaller || setup.lease != nil || fake2.callList() != "" {
		t.Fatalf("caller setup %+v calls %q", setup, fake2.callList())
	}

	// A failing volume never blocks the run.
	fake3 := newFakeTestVolume(t)
	fake3.createErr = errors.New("no memory")
	coordinator.TestVolume = fake3.TestVolume
	stderr.Reset()
	setup = prepareTestTmpdir(coordinator, WorkClassExpressTest, "op", base, &stderr)
	if setup.placement != TestTmpdirUnavailable || setup.reason != TestTmpdirReasonCreateFailed || strings.Join(setup.environment, " ") != strings.Join(base, " ") {
		t.Fatalf("failed setup %+v", setup)
	}
	if !strings.Contains(stderr.String(), "keeps the caller TMPDIR") {
		t.Fatalf("stderr %q", stderr.String())
	}
	setup.release(coordinator, &stderr)

	// Without a volume (tests, other systems) nothing is recorded.
	coordinator.TestVolume = nil
	setup = prepareTestTmpdir(coordinator, WorkClassTest, "op", base, &stderr)
	if setup.placement != "" || setup.reason != "" {
		t.Fatalf("no-volume setup %+v", setup)
	}
	for _, report := range reports {
		if report.Action == TestTmpdirActionLease && !validTestTmpdirPlacement(string(report.Placement), report.Reason) {
			t.Fatalf("report outside the vocabulary: %+v", report)
		}
	}
}

func TestIsolatedTestEnvironmentRemovesGOTMPDIR(t *testing.T) {
	const lease = "/private/tmp/pressure-tests-501/0123456789ab"
	for _, tc := range []struct {
		name    string
		environ []string
	}{
		{"user temp", []string{"HOME=/h", "TMPDIR=/var/folders/aa/bb/T/"}},
		{"unset TMPDIR", []string{"HOME=/h"}},
		{"empty GOTMPDIR", []string{"HOME=/h", "TMPDIR=/private/tmp", "GOTMPDIR="}},
		{"system GOTMPDIR twice", []string{"HOME=/h", "GOTMPDIR=/tmp", "TMPDIR=/tmp", "GOTMPDIR=/private/tmp"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			environment := isolatedTestEnvironment(tc.environ, lease)
			joined := strings.Join(environment, "\n")
			if strings.Contains(joined, "GOTMPDIR") {
				t.Fatalf("GOTMPDIR kept: %v", environment)
			}
			if strings.Count(joined, "TMPDIR=") != 1 {
				t.Fatalf("TMPDIR set more than once: %v", environment)
			}
			if got, _ := environValue(environment, "TMPDIR"); got != lease {
				t.Fatalf("TMPDIR %q", got)
			}
			if got, _ := environValue(environment, "HOME"); got != "/h" {
				t.Fatalf("other variables changed: %v", environment)
			}
		})
	}
}

func TestPrepareTestTmpdirStepsAsideUnderMemoryPressure(t *testing.T) {
	fake := newFakeTestVolume(t)
	var reports []TestTmpdirReport
	coordinator := NewWorkCoordinator(t.TempDir(), testWorkLimits()).WithTestVolume(fake.TestVolume, func(report TestTmpdirReport) {
		reports = append(reports, report)
	})
	now := time.Now()
	coordinator.Now = func() time.Time { return now }
	store := NewTelemetryStore(coordinator.Dir)
	base := []string{"TMPDIR=/private/tmp/"}
	var stderr bytes.Buffer

	// A stale latched sample does not count.
	if err := store.WriteLatest(Snapshot{Timestamp: now.Add(-headroomSampleTTL - time.Second), SwapThrashLatched: true}); err != nil {
		t.Fatal(err)
	}
	first := prepareTestTmpdir(coordinator, WorkClassTest, "op1", base, &stderr)
	if first.placement != TestTmpdirIsolated {
		t.Fatalf("stale sample moved the run: %+v", first)
	}

	// A fresh latched sample keeps new runs off the RAM disk and makes the
	// last lease out detach it.
	if err := store.WriteLatest(Snapshot{Timestamp: now, SwapThrashLatched: true}); err != nil {
		t.Fatal(err)
	}
	setup := prepareTestTmpdir(coordinator, WorkClassTest, "op2", base, &stderr)
	if setup.placement != TestTmpdirUnavailable || setup.reason != TestTmpdirReasonMemoryPressure || setup.lease != nil ||
		strings.Join(setup.environment, " ") != strings.Join(base, " ") {
		t.Fatalf("pressed setup %+v", setup)
	}
	fake.resident = 1 << 20
	first.release(coordinator, &stderr)
	if calls := fake.callList(); calls != "create,detach" {
		t.Fatalf("volume calls %q", calls)
	}
	last := reports[len(reports)-1]
	if last.Action != TestTmpdirActionReclaim || last.Reason != TestVolumeReclaimMemoryPressure || !last.Detached {
		t.Fatalf("reclaim report %+v", last)
	}

	// The latch clears: runs use the RAM disk again.
	if err := store.WriteLatest(Snapshot{Timestamp: now}); err != nil {
		t.Fatal(err)
	}
	setup = prepareTestTmpdir(coordinator, WorkClassTest, "op3", base, &stderr)
	if setup.placement != TestTmpdirIsolated || setup.reason != TestTmpdirReasonCreated {
		t.Fatalf("after the latch cleared %+v", setup)
	}
	setup.release(coordinator, &stderr)
}

func TestRunWorkCommandGivesTestLeasesTheVolume(t *testing.T) {
	fake := newFakeTestVolume(t)
	var reports []TestTmpdirReport
	coordinator := NewWorkCoordinator(t.TempDir(), testWorkLimits()).WithTestVolume(fake.TestVolume, func(report TestTmpdirReport) {
		reports = append(reports, report)
	})
	t.Setenv("TMPDIR", "/private/tmp")
	// An empty GOTMPDIR counts as unset, so a GOTMPDIR set by the caller of
	// the test (a gate, for example) does not change the result.
	t.Setenv("GOTMPDIR", "")
	t.Setenv(TestTmpdirEnv, "")
	t.Setenv(WorkOperationEnv, "")
	var stdout, stderr bytes.Buffer
	code, err := RunWorkCommand(coordinator,
		WorkRunOptions{Class: WorkClassTest, Wait: testWaitNotUnderTest, Command: []string{"/bin/sh", "-c", `printf "%s|%s" "$TMPDIR" "$GOTMPDIR"; [ -d "$TMPDIR" ] && touch "$TMPDIR/left-behind"`}},
		func() Admission { return Admission{Allowed: true, Level: LevelNormal} }, time.Millisecond,
		WorkRunStreams{Stdout: &stdout, Stderr: &stderr, CommandFactory: func(target string, args []string) (*exec.Cmd, io.WriteCloser, error) {
			return exec.Command(target, args...), nil, nil
		}})
	if code != 0 || err != nil {
		t.Fatalf("code=%d err=%v stderr=%q", code, err, stderr.String())
	}
	childTmpdir, childGoTmpdir, _ := strings.Cut(stdout.String(), "|")
	if !strings.HasPrefix(childTmpdir, fake.mountPoint()+string(filepath.Separator)) {
		t.Fatalf("child TMPDIR %q is not a lease dir under %q", childTmpdir, fake.mountPoint())
	}
	if childGoTmpdir != "" {
		t.Fatalf("child GOTMPDIR %q, want it removed", childGoTmpdir)
	}
	if _, err := os.Stat(childTmpdir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("lease dir outlived the run: %v", err)
	}
	events, err := NewWorkEventStore(coordinator.Dir).Read(WorkEventFilter{Event: WorkEventStarted})
	if err != nil || len(events) != 1 {
		t.Fatalf("started events %d err %v", len(events), err)
	}
	if events[0].TmpdirPlacement != string(TestTmpdirIsolated) || events[0].TmpdirReason != TestTmpdirReasonCreated {
		t.Fatalf("started event tmpdir %q/%q", events[0].TmpdirPlacement, events[0].TmpdirReason)
	}
	if len(reports) != 2 || reports[0].Placement != TestTmpdirIsolated || reports[1].Reason != TestVolumeReclaimKept {
		t.Fatalf("reports %+v", reports)
	}

	// A build lease keeps TMPDIR and records no placement.
	stdout.Reset()
	code, err = RunWorkCommand(coordinator,
		WorkRunOptions{Class: WorkClassBuild, Wait: testWaitNotUnderTest, Command: []string{"/bin/sh", "-c", `printf %s "$TMPDIR"`}},
		func() Admission { return Admission{Allowed: true, Level: LevelNormal} }, time.Millisecond,
		WorkRunStreams{Stdout: &stdout, Stderr: &stderr, CommandFactory: func(target string, args []string) (*exec.Cmd, io.WriteCloser, error) {
			return exec.Command(target, args...), nil, nil
		}})
	if code != 0 || err != nil || stdout.String() != "/private/tmp" {
		t.Fatalf("build run code=%d err=%v TMPDIR=%q", code, err, stdout.String())
	}
	events, _ = NewWorkEventStore(coordinator.Dir).Read(WorkEventFilter{Event: WorkEventStarted, Class: WorkClassBuild})
	if len(events) != 1 || events[0].TmpdirPlacement != "" {
		t.Fatalf("build started events %+v", events)
	}
}

func TestWorkEventTmpdirVocabulary(t *testing.T) {
	for _, tc := range []struct {
		placement, reason string
		ok                bool
	}{
		{"", "", true},
		{"isolated", "mounted", true},
		{"isolated", "created", true},
		{"caller", "caller_tmpdir", true},
		{"caller", "caller_gotmpdir", true},
		{"isolated", "caller_gotmpdir", false},
		{"off", "env", true},
		{"unavailable", "lock_timeout", true},
		{"unavailable", "memory_pressure", true},
		{"isolated", "attached", false},
		{"unavailable", "attach_failed", false},
		{"isolated", "", false},
		{"", "mounted", false},
		{"caller", "mounted", false},
		{"ramdisk", "mounted", false},
		{"unavailable", "/Users/me/tmp", false},
	} {
		if got := validTestTmpdirPlacement(tc.placement, tc.reason); got != tc.ok {
			t.Fatalf("%q/%q valid=%v, want %v", tc.placement, tc.reason, got, tc.ok)
		}
	}
	event := WorkEvent{SchemaVersion: WorkEventSchemaVersion, Timestamp: time.Now(), EventID: strings.Repeat("a", 32), OperationID: strings.Repeat("b", 32),
		LeaseID: strings.Repeat("c", 32), Event: WorkEventStarted, Class: WorkClassTest, Weight: 1, TmpdirPlacement: "isolated", TmpdirReason: "caller_tmpdir"}
	if err := event.Validate(); err == nil {
		t.Fatal("a reason from another placement passed validation")
	}
	event.TmpdirReason = "mounted"
	if err := event.Validate(); err != nil {
		t.Fatalf("valid placement refused: %v", err)
	}
}

func TestWorkLimitsTestTmpdirValidation(t *testing.T) {
	policy := DefaultPolicy(16384)
	for _, mode := range []string{"", TestTmpdirModeVolume, TestTmpdirModeInherit} {
		policy.WorkLimits.TestTmpdir = mode
		if err := policy.Validate(); err != nil {
			t.Fatalf("mode %q refused: %v", mode, err)
		}
	}
	policy.WorkLimits.TestTmpdir = "ramdisk"
	if err := policy.Validate(); err == nil || !strings.Contains(err.Error(), "test_tmpdir") {
		t.Fatalf("unknown mode accepted: %v", err)
	}
}

const testDiskImagesPlist = `<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
	<key>framework</key>
	<string>1.0</string>
	<key>images</key>
	<array>
		<dict>
			<key>hdid-pid</key>
			<integer>111</integer>
			<key>image-path</key>
			<string>/Users/me/disk.sparseimage</string>
			<key>removable</key>
			<true/>
			<key>system-entities</key>
			<array>
				<dict>
					<key>content-hint</key>
					<string>41504653-0000-11AA-AA11-00306543ECAC</string>
					<key>dev-entry</key>
					<string>/dev/disk5s1</string>
					<key>mount-point</key>
					<string>/private/tmp/pressure-tests-501</string>
				</dict>
			</array>
		</dict>
		<dict>
			<key>autodiskmount</key>
			<false/>
			<key>blockcount</key>
			<integer>16777216</integer>
			<key>hdid-pid</key>
			<integer>222</integer>
			<key>image-path</key>
			<string>ram://16777216</string>
			<key>system-entities</key>
			<array>
				<dict>
					<key>content-hint</key>
					<string></string>
					<key>dev-entry</key>
					<string>/dev/disk17</string>
				</dict>
				<dict>
					<key>content-hint</key>
					<string>EF57347C-0000-11AA-AA11-00306543ECAC</string>
					<key>dev-entry</key>
					<string>/dev/disk18</string>
				</dict>
				<dict>
					<key>content-hint</key>
					<string>41504653-0000-11AA-AA11-00306543ECAC</string>
					<key>dev-entry</key>
					<string>/dev/disk18s1</string>
					<key>mount-point</key>
					<string>/private/tmp/pressure-tests-502</string>
				</dict>
			</array>
		</dict>
	</array>
</dict>
</plist>
`

func TestParseDiskImagesFindsTheRAMDiskVolumeAndServer(t *testing.T) {
	images, err := parseDiskImages([]byte(testDiskImagesPlist))
	if err != nil || len(images) != 2 {
		t.Fatalf("images %+v err %v", images, err)
	}
	if images[1].ImagePath != "ram://16777216" || images[1].PID != 222 || len(images[1].Entities) != 3 {
		t.Fatalf("RAM disk image %+v", images[1])
	}
	if got := apfsVolumeOn(images, "/dev/disk17"); got != "/dev/disk18s1" {
		t.Fatalf("APFS volume on the RAM disk %q", got)
	}
	// A disk image is never taken for the RAM disk, even with an APFS
	// volume or at the mount point.
	if got := apfsVolumeOn(images, "/dev/disk5s1"); got != "" {
		t.Fatalf("APFS volume of a disk image %q", got)
	}
	if got := ramDiskServer(images, "/private/tmp/pressure-tests-501"); got != 0 {
		t.Fatalf("server of a disk image mount %d", got)
	}
	if got := ramDiskServer(images, "/private/tmp/pressure-tests-502"); got != 222 {
		t.Fatalf("RAM disk server %d", got)
	}
	if got := apfsVolumeOn(images, "/dev/disk99"); got != "" {
		t.Fatalf("volume of an unknown device %q", got)
	}
	for _, bad := range []string{
		"",
		"<plist><array><string>x</string></array></plist>",
		"<plist><dict><key>images</key><array><dict><key>hdid-pid</key><integer>x</integer></dict></array></dict></plist>",
		"<plist><dict><key>a</key>",
	} {
		if _, err := parseDiskImages([]byte(bad)); err == nil {
			t.Fatalf("malformed list accepted: %q", bad)
		}
	}
}

func TestTestVolumeReclaimReasons(t *testing.T) {
	for _, tc := range []struct {
		reclaim TestVolumeReclaim
		want    string
	}{
		{TestVolumeReclaim{}, ""},
		{TestVolumeReclaim{Ran: true}, TestVolumeReclaimKept},
		{TestVolumeReclaim{Ran: true, SweptDirs: 2}, TestVolumeReclaimStaleDirs},
		{TestVolumeReclaim{Ran: true, SweptDirs: 2, Detached: true}, TestVolumeReclaimOverCap},
		{TestVolumeReclaim{Ran: true, MemoryPressure: true}, TestVolumeReclaimKept},
		{TestVolumeReclaim{Ran: true, MemoryPressure: true, Detached: true}, TestVolumeReclaimMemoryPressure},
		{TestVolumeReclaim{Ran: true, MemoryPressure: true, DetachFailed: true}, TestVolumeReclaimDetachFailed},
	} {
		if got := tc.reclaim.Reason(); got != tc.want {
			t.Fatalf("%+v reason %q, want %q", tc.reclaim, got, tc.want)
		}
	}
}

func TestWorkLimitsTestTmpdirRootValidation(t *testing.T) {
	policy := DefaultPolicy(16384)
	policy.WorkLimits.TestTmpdirRoot = "/Volumes/pressure-scratch"
	if err := policy.Validate(); err != nil {
		t.Fatalf("clean absolute test_tmpdir_root rejected: %v", err)
	}
	for _, bad := range []string{"relative/path", "/", "/Volumes/a/../b"} {
		policy.WorkLimits.TestTmpdirRoot = bad
		if err := policy.Validate(); err == nil {
			t.Fatalf("bad test_tmpdir_root %q accepted", bad)
		}
	}
}

func TestSuppressVolumeDaemonsCreatesMarkers(t *testing.T) {
	root := t.TempDir()
	suppressVolumeDaemons(root)
	for _, rel := range []string{".metadata_never_index", filepath.Join(".fseventsd", "no_log")} {
		if _, err := os.Stat(filepath.Join(root, rel)); err != nil {
			t.Fatalf("expected marker %s: %v", rel, err)
		}
	}
}

func TestStaticTestVolumeSkipsMemoryPressureAndNeverDetaches(t *testing.T) {
	fake := newFakeTestVolume(t)
	fake.Static = true
	fake.setMounted(fake.mountPoint(), true)
	detached := false
	fake.Detach = func(context.Context, string) error {
		detached = true
		return nil
	}
	coordinator := NewWorkCoordinator(t.TempDir(), testWorkLimits()).WithTestVolume(fake.TestVolume, nil)
	now := time.Now()
	coordinator.Now = func() time.Time { return now }
	if err := NewTelemetryStore(coordinator.Dir).WriteLatest(Snapshot{
		Timestamp: now, Level: LevelWarning, SwapThrashLatched: true,
	}); err != nil {
		t.Fatal(err)
	}
	var stderr bytes.Buffer
	setup := prepareTestTmpdir(coordinator, WorkClassTest, "abcdef0123456789", []string{"TMPDIR=/private/tmp"}, &stderr)
	if setup.placement != TestTmpdirIsolated || setup.reason != TestTmpdirReasonMounted {
		t.Fatalf("static volume placement=%q reason=%q, want isolated/mounted even under swap latch", setup.placement, setup.reason)
	}
	setup.release(coordinator, &stderr)
	if detached {
		t.Fatal("static volume must never call Detach on reclaim")
	}
}

func TestStaticTestVolumeFailsClosedWhenNotSeparateDevice(t *testing.T) {
	plainDir := filepath.Join(t.TempDir(), "not-mounted")
	if err := os.MkdirAll(plainDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if mountedSeparateDevice(plainDir) {
		t.Fatal("plain subdirectory on same filesystem reported as separate mounted device")
	}
	vol := NewStaticTestVolume(t.TempDir(), plainDir)
	if _, reason, err := vol.Acquire(context.Background(), "0123456789abcdef"); err == nil || reason != TestTmpdirReasonCreateFailed {
		t.Fatalf("unmounted static volume acquire: reason=%q err=%v, want create_failed error", reason, err)
	}
}

// goTempDirHelperEnv makes TestHelperPrintsGoTestTempDir print its
// t.TempDir; any other run skips it.
const goTempDirHelperEnv = "SESSION_PRESSURE_GO_TEMPDIR_HELPER"

// TestHelperPrintsGoTestTempDir is the child of
// TestRunWorkCommandPutsGoTestTempDirsOnTheVolume.
func TestHelperPrintsGoTestTempDir(t *testing.T) {
	if os.Getenv(goTempDirHelperEnv) != "1" {
		t.Skip("child of TestRunWorkCommandPutsGoTestTempDirsOnTheVolume")
	}
	os.Stdout.WriteString("GO_TEMPDIR=" + t.TempDir() + "\n")
}

// TestRunWorkCommandPutsGoTestTempDirsOnTheVolume runs a real Go test binary
// (this one) as a test lease and checks where its t.TempDir lands. The first
// version set GOTMPDIR to the caller's temp directory, and Go test binaries
// make t.TempDir under GOTMPDIR, so every Go test temp file stayed off the
// volume while TMPDIR pointed at it.
func TestRunWorkCommandPutsGoTestTempDirsOnTheVolume(t *testing.T) {
	fake := newFakeTestVolume(t)
	coordinator := NewWorkCoordinator(t.TempDir(), testWorkLimits()).WithTestVolume(fake.TestVolume, nil)
	t.Setenv("TMPDIR", "/private/tmp")
	// An agent shell has no GOTMPDIR; a gate that sets one must not decide
	// this test.
	t.Setenv("GOTMPDIR", "")
	os.Unsetenv("GOTMPDIR")
	t.Setenv(TestTmpdirEnv, "")
	t.Setenv(WorkOperationEnv, "")
	t.Setenv(goTempDirHelperEnv, "1")
	var stdout, stderr bytes.Buffer
	code, err := RunWorkCommand(coordinator,
		WorkRunOptions{Class: WorkClassTest, Wait: testWaitNotUnderTest, Command: []string{os.Args[0], "-test.run=^TestHelperPrintsGoTestTempDir$", "-test.count=1"}},
		func() Admission { return Admission{Allowed: true, Level: LevelNormal} }, time.Millisecond,
		WorkRunStreams{Stdout: &stdout, Stderr: &stderr, CommandFactory: func(target string, args []string) (*exec.Cmd, io.WriteCloser, error) {
			return exec.Command(target, args...), nil, nil
		}})
	if code != 0 || err != nil {
		t.Fatalf("code=%d err=%v stdout=%q stderr=%q", code, err, stdout.String(), stderr.String())
	}
	_, rest, found := strings.Cut(stdout.String(), "GO_TEMPDIR=")
	dir, _, _ := strings.Cut(rest, "\n")
	if !found || !strings.HasPrefix(dir, fake.mountPoint()+string(filepath.Separator)) {
		t.Fatalf("child t.TempDir %q is not on the volume %q (stdout %q)", dir, fake.mountPoint(), stdout.String())
	}
}

func TestSnapshotMemoryPressedCoversSwapRateAndFreePercent(t *testing.T) {
	now := time.Now()
	cases := []struct {
		name string
		snap Snapshot
		want bool
	}{
		{"empty zero snapshot", Snapshot{Timestamp: now}, false},
		{"healthy 48g host", Snapshot{Timestamp: now, PhysicalMemoryMB: 49152, FreePercent: 90, SwapIOAvailable: true, SwapOutMBPerSecond: 1.5}, false},
		{"latched swap thrash", Snapshot{Timestamp: now, SwapThrashLatched: true}, true},
		{"swap out warning rate", Snapshot{Timestamp: now, PhysicalMemoryMB: 49152, FreePercent: 80, SwapIOAvailable: true, SwapOutMBPerSecond: 8.0}, true},
		{"swap out unavailable ignored", Snapshot{Timestamp: now, PhysicalMemoryMB: 49152, FreePercent: 80, SwapIOAvailable: false, SwapOutMBPerSecond: 20.0}, false},
		{"free percent warning rung", Snapshot{Timestamp: now, PhysicalMemoryMB: 49152, FreePercent: 25}, true},
		{"free percent just above warning", Snapshot{Timestamp: now, PhysicalMemoryMB: 49152, FreePercent: 26}, false},
		{"free percent zero with physical memory", Snapshot{Timestamp: now, PhysicalMemoryMB: 16384, FreePercent: 0}, true},
	}
	for _, tc := range cases {
		if got := snapshotMemoryPressed(tc.snap); got != tc.want {
			t.Errorf("%s: snapshotMemoryPressed = %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestTestVolumeReclaimSweepsDeadOwnerBeforeStaleCutoff(t *testing.T) {
	fake := newFakeTestVolume(t)
	now := time.Now()
	fake.Now = func() time.Time { return now }
	fake.StaleLease = 6 * time.Hour
	fake.DeadOwnerGrace = 15 * time.Minute
	alive := map[int]bool{101: true}
	fake.ProcessAlive = func(pid int) bool { return alive[pid] }

	lease, _, err := fake.Acquire(context.Background(), "aaaa1111bbbb")
	if err != nil {
		t.Fatal(err)
	}
	// Owner PID metadata stays outside the lease TMPDIR.
	if entries, err := os.ReadDir(lease.Dir); err != nil || len(entries) != 0 {
		t.Fatalf("expected empty lease TMPDIR, got %v err=%v", entries, err)
	}

	makeLeftover := func(name string, age time.Duration, pid int) string {
		t.Helper()
		dir := filepath.Join(fake.mountPoint(), name)
		if err := os.MkdirAll(filepath.Join(dir, "sub"), 0o700); err != nil {
			t.Fatal(err)
		}
		ts := now.Add(-age)
		if err := os.Chtimes(dir, ts, ts); err != nil {
			t.Fatal(err)
		}
		if pid > 0 {
			fake.recordLeaseOwner(0, name, pid)
		}
		return dir
	}

	deadPastGrace := makeLeftover("dead00000001", 20*time.Minute, 202)
	deadInGrace := makeLeftover("dead00000002", 5*time.Minute, 203)
	liveOwner := makeLeftover("110000000003", 20*time.Minute, 101)
	unmarked := makeLeftover("abcd00000004", 20*time.Minute, 0)
	// Also leave a dangling PID marker whose directory is already gone.
	fake.recordLeaseOwner(0, "000000000099", 999)

	reclaim, err := lease.Release(false)
	if err != nil || reclaim.SweptDirs != 1 || reclaim.Reason() != TestVolumeReclaimStaleDirs {
		t.Fatalf("reclaim = %+v err=%v, want SweptDirs=1 stale_dirs", reclaim, err)
	}
	if _, err := os.Stat(deadPastGrace); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("dead owner past grace was not swept: %v", err)
	}
	for label, dir := range map[string]string{"deadInGrace": deadInGrace, "liveOwner": liveOwner, "unmarked": unmarked} {
		if _, err := os.Stat(dir); err != nil {
			t.Fatalf("%s was swept too early: %v", label, err)
		}
	}
	if _, err := os.Stat(fake.ownerPath("000000000099")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("dangling owner pid marker was not removed: %v", err)
	}
	if _, err := os.Stat(fake.ownerPath("dead00000001")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("swept owner pid marker was not removed: %v", err)
	}
}

func TestDefaultTestVolumeReclaimCapIs512MiB(t *testing.T) {
	if testVolumeReclaimBytes != 512<<20 {
		t.Fatalf("testVolumeReclaimBytes = %d, want %d", testVolumeReclaimBytes, 512<<20)
	}
}

func newRotatingFakeTestVolume(t *testing.T) *fakeTestVolume {
	t.Helper()
	fake := newFakeTestVolume(t)
	fake.Rotate = true
	fake.RotateCheck = time.Nanosecond
	return fake
}

func (fake *fakeTestVolume) setResidentAt(mountPoint string, size int64) {
	fake.mu.Lock()
	defer fake.mu.Unlock()
	fake.residentAt[mountPoint] = size
}

func mustAcquire(t *testing.T, fake *fakeTestVolume, id string) (*TestTmpdirLease, string) {
	t.Helper()
	lease, reason, err := fake.Acquire(context.Background(), id)
	if err != nil {
		t.Fatalf("acquire %s: reason=%q err=%v", id, reason, err)
	}
	return lease, reason
}

// While leases overlap there is no last lease out. A lease that leaves a
// generation past the reclaim size retires it: new leases start the next
// generation on a new RAM disk, and the last lease out of the retired one
// detaches it at any size.
func TestTestVolumeRotatesWhileLeasesOverlap(t *testing.T) {
	fake := newRotatingFakeTestVolume(t)
	first, reason := mustAcquire(t, fake, "aaaaaaaaaaa1")
	if reason != TestTmpdirReasonCreated || first.Generation != 0 || first.Dir != filepath.Join(fake.MountPoint, "aaaaaaaaaaa1") {
		t.Fatalf("first lease %+v reason %q", first, reason)
	}
	second, _ := mustAcquire(t, fake, "aaaaaaaaaaa2")
	third, _ := mustAcquire(t, fake, "aaaaaaaaaaa3")

	// At the reclaim size the generation stays current.
	fake.resident = 100 << 20
	reclaim, err := third.Release(false)
	if err != nil || reclaim.Ran || reclaim.Rotation.Reason != "" || fake.currentGeneration() != 0 {
		t.Fatalf("release at the cap: %+v %v gen %d", reclaim, err, fake.currentGeneration())
	}

	fake.resident = 200 << 20
	reclaim, err = second.Release(false)
	want := TestVolumeRotation{Reason: TestVolumeRotateOverCap, Generation: 0, ResidentMB: 200}
	if err != nil || reclaim.Ran || reclaim.Rotation != want || fake.currentGeneration() != 1 {
		t.Fatalf("release past the cap: %+v %v gen %d", reclaim, err, fake.currentGeneration())
	}

	// Generation 0 still has a lease; a new lease starts generation 1.
	fourth, reason := mustAcquire(t, fake, "aaaaaaaaaaa4")
	if reason != TestTmpdirReasonCreated || fourth.Generation != 1 || fourth.Dir != filepath.Join(fake.MountPoint+"-1", "aaaaaaaaaaa4") {
		t.Fatalf("lease after rotation %+v reason %q", fourth, reason)
	}
	if _, err := os.Stat(first.Dir); err != nil {
		t.Fatalf("rotation touched a live lease on the retired generation: %v", err)
	}

	fake.setResidentAt(fake.MountPoint, 1<<20)
	reclaim, err = first.Release(false)
	if err != nil || !reclaim.Ran || !reclaim.Retired || !reclaim.Detached || reclaim.Generation != 0 || reclaim.Reason() != TestVolumeReclaimRetired {
		t.Fatalf("last lease out of the retired generation: %+v %v", reclaim, err)
	}
	if calls := fake.callList(); calls != "create,create-1,detach" {
		t.Fatalf("volume calls %q", calls)
	}
	// Generation 0 keeps its lock file, which builds from before
	// generations still use.
	if _, err := os.Stat(fake.lockPath()); err != nil {
		t.Fatalf("generation 0 lock file: %v", err)
	}

	fake.setResidentAt(fake.MountPoint+"-1", 1<<20)
	reclaim, err = fourth.Release(false)
	if err != nil || !reclaim.Ran || reclaim.Retired || reclaim.Detached || reclaim.Generation != 1 || reclaim.Reason() != TestVolumeReclaimKept {
		t.Fatalf("last lease out of the current generation: %+v %v", reclaim, err)
	}
}

// When the most RAM disks allowed are mounted, the current generation stays
// current and grows; its last lease out still detaches it past the size.
func TestTestVolumeGenerationBytesSplitsTheBudget(t *testing.T) {
	const budget = int64(8 << 30)
	for _, c := range []struct {
		generations int
		want        int64
	}{{0, budget}, {1, budget}, {2, budget / 2}, {3, budget / 3}} {
		if got := testVolumeGenerationBytes(budget, c.generations); got != c.want {
			t.Fatalf("testVolumeGenerationBytes(%d, %d) = %d, want %d", budget, c.generations, got, c.want)
		}
	}
	// Every generation that can be mounted at once at its full size stays
	// within the budget.
	if all := testVolumeGenerationBytes(budget, testVolumeMaxGenerations) * testVolumeMaxGenerations; all > budget {
		t.Fatalf("%d generations hold %d bytes, more than the %d budget", testVolumeMaxGenerations, all, budget)
	}
}

func TestTestVolumeRotationStopsAtTheGenerationCap(t *testing.T) {
	fake := newRotatingFakeTestVolume(t)
	fake.MaxGenerations = 1
	first, _ := mustAcquire(t, fake, "aaaaaaaaaaa1")
	second, _ := mustAcquire(t, fake, "aaaaaaaaaaa2")
	fake.resident = 200 << 20
	reclaim, err := second.Release(false)
	if err != nil || reclaim.Rotation.Reason != TestVolumeRotateGenerationCap || reclaim.Rotation.ResidentMB != 200 || fake.currentGeneration() != 0 {
		t.Fatalf("release at the generation cap: %+v %v gen %d", reclaim, err, fake.currentGeneration())
	}
	reclaim, err = first.Release(false)
	if err != nil || !reclaim.Detached || reclaim.Retired || reclaim.Reason() != TestVolumeReclaimOverCap {
		t.Fatalf("last lease out: %+v %v", reclaim, err)
	}

	// The default allows one retired generation next to the current one.
	fake = newRotatingFakeTestVolume(t)
	draining, _ := mustAcquire(t, fake, "bbbbbbbbbbb1")
	if _, err := fake.retireGeneration(0); err != nil {
		t.Fatal(err)
	}
	third, _ := mustAcquire(t, fake, "bbbbbbbbbbb2")
	fourth, _ := mustAcquire(t, fake, "bbbbbbbbbbb3")
	fake.resident = 200 << 20
	if reclaim, _ := fourth.Release(false); reclaim.Rotation.Reason != TestVolumeRotateGenerationCap || fake.currentGeneration() != 1 {
		t.Fatalf("a third generation was started: %+v gen %d", reclaim, fake.currentGeneration())
	}
	// Once the retired generation is gone, the current one can retire.
	if reclaim, _ := draining.Release(false); reclaim.Reason() != TestVolumeReclaimRetired {
		t.Fatalf("draining release: %+v", reclaim)
	}
	fifth, _ := mustAcquire(t, fake, "bbbbbbbbbbb4")
	if reclaim, _ := fifth.Release(false); reclaim.Rotation.Reason != TestVolumeRotateOverCap || fake.currentGeneration() != 2 {
		t.Fatalf("rotation after the retired generation left: %+v gen %d", reclaim, fake.currentGeneration())
	}
	_, _ = third.Release(false)
}

// One memory check for each RotateCheck interval, whatever the lease count.
func TestTestVolumeRotationChecksOncePerInterval(t *testing.T) {
	fake := newRotatingFakeTestVolume(t)
	fake.RotateCheck = time.Hour
	checks := 0
	resident := fake.Resident
	fake.Resident = func(mountPoint string) (int64, error) {
		checks++
		return resident(mountPoint)
	}
	first, _ := mustAcquire(t, fake, "aaaaaaaaaaa1")
	second, _ := mustAcquire(t, fake, "aaaaaaaaaaa2")
	third, _ := mustAcquire(t, fake, "aaaaaaaaaaa3")
	fake.resident = 1 << 20
	if reclaim, _ := third.Release(false); reclaim.Rotation.Reason != "" || checks != 1 {
		t.Fatalf("first check: %+v checks %d", reclaim, checks)
	}
	fake.resident = 200 << 20
	if reclaim, _ := second.Release(false); reclaim.Rotation.Reason != "" || checks != 1 || fake.currentGeneration() != 0 {
		t.Fatalf("a second check ran inside the interval: %+v checks %d", reclaim, checks)
	}
	if reclaim, _ := first.Release(false); !reclaim.Detached || reclaim.Reason() != TestVolumeReclaimOverCap {
		t.Fatalf("last lease out: %+v", reclaim)
	}
}

// A process that read the generation before another lease retired it makes
// no lease there and creates nothing there. When no lease holds the retired
// generation it detaches it, and Acquire goes on to the new generation.
func TestTestVolumeAcquireLeavesARetiredGeneration(t *testing.T) {
	fake := newRotatingFakeTestVolume(t)
	fake.resident = 1 << 20
	lease, _ := mustAcquire(t, fake, "aaaaaaaaaaa1")
	if reclaim, err := lease.Release(false); err != nil || reclaim.Detached {
		t.Fatalf("small last lease out: %+v %v", reclaim, err)
	}
	if retired, err := fake.retireGeneration(0); !retired || err != nil {
		t.Fatalf("retire generation 0: %v %v", retired, err)
	}
	if retired, err := fake.retireGeneration(0); retired || err != nil {
		t.Fatalf("generation 0 was retired twice: %v %v", retired, err)
	}
	got, _, retired, err := fake.acquireGeneration(context.Background(), 0, "aaaaaaaaaaa2", time.Now().Add(time.Second))
	if got != nil || !retired || err != nil {
		t.Fatalf("acquire on a retired generation: %+v %v %v", got, retired, err)
	}
	if calls := fake.callList(); calls != "create,detach" {
		t.Fatalf("volume calls %q", calls)
	}
	if _, err := os.Stat(filepath.Join(fake.MountPoint, "aaaaaaaaaaa2")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("a lease dir was made on a retired generation: %v", err)
	}
	next, reason := mustAcquire(t, fake, "aaaaaaaaaaa3")
	if next.Generation != 1 || reason != TestTmpdirReasonCreated {
		t.Fatalf("acquire after retirement: %+v %q", next, reason)
	}
	// A retired generation is never created again.
	fake.setMounted(fake.MountPoint, false)
	if _, _, retired, _ := fake.acquireGeneration(context.Background(), 0, "aaaaaaaaaaa4", time.Now().Add(time.Second)); !retired {
		t.Fatal("acquire on an unmounted retired generation did not leave it")
	}
	if calls := fake.callList(); calls != "create,detach,create-1" {
		t.Fatalf("a retired generation was created again: %q", calls)
	}
}

// A lease that was killed leaves its retired generation mounted with no lease
// on it. The next reclaim of any generation detaches it, and forgets retired
// generations that were never mounted.
func TestTestVolumeReclaimDetachesRetiredGenerationsWithoutLeases(t *testing.T) {
	fake := newRotatingFakeTestVolume(t)
	fake.resident = 1 << 20
	killed, _ := mustAcquire(t, fake, "aaaaaaaaaaa1")
	if _, err := fake.retireGeneration(0); err != nil {
		t.Fatal(err)
	}
	_ = killed.lock.Close() // the process died; its lease directory stays
	if err := os.WriteFile(fake.lockPathFor(1), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := fake.retireGeneration(1); err != nil {
		t.Fatal(err)
	}
	lease, _ := mustAcquire(t, fake, "aaaaaaaaaaa2")
	if lease.Generation != 2 {
		t.Fatalf("lease generation %d, want 2", lease.Generation)
	}
	reclaim, err := lease.Release(false)
	if err != nil || reclaim.Detached || reclaim.RetiredDetached != 1 || reclaim.Reason() != TestVolumeReclaimKept {
		t.Fatalf("reclaim %+v %v", reclaim, err)
	}
	if calls := fake.callList(); calls != "create,create-2,detach" {
		t.Fatalf("volume calls %q", calls)
	}
	if _, err := os.Stat(fake.lockPathFor(1)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("lock file of a retired, never mounted generation kept: %v", err)
	}
	if _, err := os.Stat(fake.lockPath()); err != nil {
		t.Fatalf("generation 0 lock file removed: %v", err)
	}

	// A retired generation that a lease still holds is left alone.
	holder, _ := mustAcquire(t, fake, "aaaaaaaaaaa3")
	if _, err := fake.retireGeneration(2); err != nil {
		t.Fatal(err)
	}
	other, _ := mustAcquire(t, fake, "aaaaaaaaaaa4")
	if reclaim, _ := other.Release(false); reclaim.RetiredDetached != 0 || strings.Contains(fake.callList(), "detach-2") {
		t.Fatalf("a held retired generation was detached: %+v calls %q", reclaim, fake.callList())
	}
	if reclaim, _ := holder.Release(false); !reclaim.Detached || reclaim.Reason() != TestVolumeReclaimRetired {
		t.Fatalf("holder release: %+v", reclaim)
	}
}

// The run reports each rotation, and each lease and reclaim carries its
// generation.
// TestPrepareTestTmpdirReportsUsedSpace checks where used space is taken: a
// lease reports the space other leases use when it starts, and a release
// reports the space in use with its own files still there.
func TestPrepareTestTmpdirReportsUsedSpace(t *testing.T) {
	fake := newRotatingFakeTestVolume(t)
	fake.Used = func(mountPoint string) (int64, error) {
		var total int64
		err := filepath.WalkDir(mountPoint, func(_ string, entry fs.DirEntry, err error) error {
			if err != nil || entry.IsDir() {
				return err
			}
			info, err := entry.Info()
			if err == nil {
				total += info.Size()
			}
			return err
		})
		return total, err
	}
	var reports []TestTmpdirReport
	coordinator := NewWorkCoordinator(t.TempDir(), testWorkLimits()).WithTestVolume(fake.TestVolume, func(report TestTmpdirReport) {
		reports = append(reports, report)
	})
	base := []string{"TMPDIR=/private/tmp"}
	var stderr bytes.Buffer
	write := func(setup testTmpdirSetup, mb int) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(setup.lease.Dir, "data"), make([]byte, mb<<20), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	first := prepareTestTmpdir(coordinator, WorkClassTest, "aaaaaaaaaaa1", base, &stderr)
	write(first, 3)
	second := prepareTestTmpdir(coordinator, WorkClassTest, "aaaaaaaaaaa2", base, &stderr)
	write(second, 2)
	fake.resident = 200 << 20
	second.release(coordinator, &stderr)
	first.release(coordinator, &stderr)
	got := make([]string, 0, len(reports))
	for _, report := range reports {
		got = append(got, fmt.Sprintf("%s/%s/g%d/used%dMB", report.Action, report.Reason, report.Generation, report.UsedMB))
	}
	want := []string{
		"lease/created/g0/used0MB", "lease/mounted/g0/used3MB",
		"rotate/over_cap/g0/used5MB",
		"reclaim/retired/g0/used3MB",
	}
	if strings.Join(got, " ") != strings.Join(want, " ") || stderr.Len() != 0 {
		t.Fatalf("reports %v, want %v (stderr %q)", got, want, stderr.String())
	}
}

func TestVolumeUsedBytesReadsTheMountedFileSystem(t *testing.T) {
	if used, err := volumeUsedBytes(t.TempDir()); err != nil || used <= 0 {
		t.Fatalf("used=%d err=%v", used, err)
	}
	if _, err := volumeUsedBytes(filepath.Join(t.TempDir(), "missing")); err == nil {
		t.Fatal("a missing mount point reported used space")
	}
	// A volume without a Used hook reports 0, unknown.
	fake := newFakeTestVolume(t)
	if got := fake.usedMB(0); got != 0 {
		t.Fatalf("usedMB without a hook = %d", got)
	}
}

func TestPrepareTestTmpdirReportsRotation(t *testing.T) {
	fake := newRotatingFakeTestVolume(t)
	var reports []TestTmpdirReport
	coordinator := NewWorkCoordinator(t.TempDir(), testWorkLimits()).WithTestVolume(fake.TestVolume, func(report TestTmpdirReport) {
		reports = append(reports, report)
	})
	base := []string{"TMPDIR=/private/tmp"}
	var stderr bytes.Buffer
	first := prepareTestTmpdir(coordinator, WorkClassTest, "aaaaaaaaaaa1", base, &stderr)
	second := prepareTestTmpdir(coordinator, WorkClassTest, "aaaaaaaaaaa2", base, &stderr)
	fake.resident = 200 << 20
	second.release(coordinator, &stderr)
	third := prepareTestTmpdir(coordinator, WorkClassTest, "aaaaaaaaaaa3", base, &stderr)
	fake.setResidentAt(fake.MountPoint, 300<<20)
	first.release(coordinator, &stderr)
	fake.setResidentAt(fake.MountPoint+"-1", 1<<20)
	third.release(coordinator, &stderr)
	got := make([]string, 0, len(reports))
	for _, report := range reports {
		got = append(got, fmt.Sprintf("%s/%s/g%d/%dMB", report.Action, report.Reason, report.Generation, report.ResidentMB))
	}
	want := []string{
		"lease/created/g0/0MB", "lease/mounted/g0/0MB",
		"rotate/over_cap/g0/200MB",
		"lease/created/g1/0MB",
		"reclaim/retired/g0/300MB",
		"reclaim/kept/g1/1MB",
	}
	if strings.Join(got, " ") != strings.Join(want, " ") || stderr.Len() != 0 {
		t.Fatalf("reports %v, want %v (stderr %q)", got, want, stderr.String())
	}
}
