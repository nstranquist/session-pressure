package sessionpressure

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

// Test leases get TMPDIR on a volume of their own, an APFS RAM disk
// (test_volume_darwin.go). The mac-resource-headroom-v4 rule holds new work
// during the fsync stalls seen under many test processes that create, sync
// and delete fresh SQLite files at once. A separate volume keeps that churn
// off the volume that holds the agent stores. The volume is a RAM disk, so
// syncs on it do not wait for storage.
//
// Files on it last one lease: the lease directory goes away when the lease
// ends. APFS on a RAM disk does not give back the memory of deleted files:
// create and delete churn grows the RAM disk's memory toward its full size
// while it holds only a few MB. So the last lease out detaches it past a
// size, or when memory is short.
//
// While leases overlap there is no last lease out. So the RAM disk has
// generations: a lease that leaves a RAM disk past the same size retires it,
// new leases start the next generation on a new RAM disk, and the last lease
// out of a retired generation detaches it. Memory then follows the churn of
// the leases that started on a generation, not all churn since the first one.

// TestTmpdirEnv set to "inherit" keeps the caller's TMPDIR for one run.
const TestTmpdirEnv = "SESSION_PRESSURE_TEST_TMPDIR"

// Values of WorkLimits.TestTmpdir. "" means volume.
const (
	TestTmpdirModeVolume  = "volume"
	TestTmpdirModeInherit = "inherit"
)

// TestTmpdirPlacement says where a test lease's TMPDIR pointed.
type TestTmpdirPlacement string

const (
	// TestTmpdirIsolated: a lease directory on the test volume.
	TestTmpdirIsolated TestTmpdirPlacement = "isolated"
	// TestTmpdirCaller: the caller set its own TMPDIR or GOTMPDIR, and the
	// run keeps both.
	TestTmpdirCaller TestTmpdirPlacement = "caller"
	// TestTmpdirOff: the policy or the caller turned the volume off.
	TestTmpdirOff TestTmpdirPlacement = "off"
	// TestTmpdirUnavailable: the volume could not be used; the run kept the
	// caller's TMPDIR.
	TestTmpdirUnavailable TestTmpdirPlacement = "unavailable"
)

// Reasons, one closed set for each placement.
const (
	TestTmpdirReasonMounted        = "mounted"
	TestTmpdirReasonCreated        = "created"
	TestTmpdirReasonCallerTmpdir   = "caller_tmpdir"
	TestTmpdirReasonCallerGotmpdir = "caller_gotmpdir"
	TestTmpdirReasonPolicy         = "policy"
	TestTmpdirReasonEnv            = "env"
	TestTmpdirReasonLockTimeout    = "lock_timeout"
	TestTmpdirReasonCreateFailed   = "create_failed"
	TestTmpdirReasonNotMounted     = "not_mounted"
	TestTmpdirReasonLeaseDirFailed = "lease_dir_failed"
	TestTmpdirReasonUnsafeMount    = "unsafe_mount_point"
	TestTmpdirReasonMemoryPressure = "memory_pressure"
)

var testTmpdirReasons = map[TestTmpdirPlacement][]string{
	TestTmpdirIsolated: {TestTmpdirReasonMounted, TestTmpdirReasonCreated},
	TestTmpdirCaller:   {TestTmpdirReasonCallerTmpdir, TestTmpdirReasonCallerGotmpdir},
	TestTmpdirOff:      {TestTmpdirReasonPolicy, TestTmpdirReasonEnv},
	TestTmpdirUnavailable: {TestTmpdirReasonLockTimeout, TestTmpdirReasonCreateFailed, TestTmpdirReasonNotMounted,
		TestTmpdirReasonLeaseDirFailed, TestTmpdirReasonUnsafeMount, TestTmpdirReasonMemoryPressure},
}

// validTestTmpdirPlacement accepts an empty pair (the run is not a test
// lease, or the host has no test volume) or a placement with one of its
// reasons.
func validTestTmpdirPlacement(placement, reason string) bool {
	if placement == "" {
		return reason == ""
	}
	return slices.Contains(testTmpdirReasons[TestTmpdirPlacement(placement)], reason)
}

// Test TMPDIR telemetry actions.
const (
	TestTmpdirActionLease   = "lease"
	TestTmpdirActionReclaim = "reclaim"
	TestTmpdirActionRotate  = "rotate"
)

// Reclaim reasons, for each time the last lease out ran a reclaim.
const (
	TestVolumeReclaimKept           = "kept"
	TestVolumeReclaimStaleDirs      = "stale_dirs"
	TestVolumeReclaimOverCap        = "over_cap"
	TestVolumeReclaimMemoryPressure = "memory_pressure"
	TestVolumeReclaimRetired        = "retired"
	TestVolumeReclaimDetachFailed   = "detach_failed"
)

// Rotate reasons, for each time a lease that was not the last one out found
// its generation past the reclaim size.
const (
	// TestVolumeRotateOverCap: the lease retired the generation.
	TestVolumeRotateOverCap = "over_cap"
	// TestVolumeRotateGenerationCap: the generation stays current because
	// the most RAM disks allowed at once are mounted.
	TestVolumeRotateGenerationCap = "generation_cap"
)

// TestTmpdirReport is one content-free observation for product telemetry:
// numbers and closed-vocabulary labels only. Generation is the RAM disk
// generation of an isolated lease, a reclaim or a rotation.
type TestTmpdirReport struct {
	Action            string
	Placement         TestTmpdirPlacement
	Reason            string
	SetupMilliseconds int64
	ResidentMB        int64
	SweptDirs         int
	Detached          bool
	Generation        int64
	RetiredDetached   int
	// UsedMB is the space in use on the generation's volume: when an
	// isolated lease starts (before it writes), and, for a reclaim or a
	// rotation, when the releasing lease ended, with its own files still
	// there. 0 when unknown.
	UsedMB int64
}

const (
	testVolumeName = "session-pressure-tests"
	// testVolumeLeaseIDLen keeps lease paths short: a Unix socket path must
	// fit in sun_path, and tests bind sockets in TMPDIR.
	testVolumeLeaseIDLen = 12
	testVolumeLockPoll   = 25 * time.Millisecond
	testVolumeAttempts   = 3
	testTmpdirSetupLimit = 2 * time.Minute
	// testVolumeReclaimBytes is the RAM disk memory above which the last
	// lease out detaches it. APFS copy-on-write on the RAM disk does not give
	// back the memory of deleted files, so 512 MiB resets bloated disks twice
	// as early while keeping steady-state small runs mounted.
	testVolumeReclaimBytes = 512 << 20
	// testVolumeStaleLease is how old an unmarked leftover lease directory
	// must be before the last lease out removes it.
	testVolumeStaleLease = 6 * time.Hour
	// testVolumeDeadOwnerGrace is how old a leftover lease directory whose
	// recorded owner PID is no longer alive must be before reclaim removes it,
	// leaving room for orphaned child test processes to exit.
	testVolumeDeadOwnerGrace = 15 * time.Minute
	// testVolumeRotateCheck is the shortest time between two memory checks
	// of the current generation by leases that are not the last one out. A
	// check reads the disk image table and one process size (about 20 ms).
	testVolumeRotateCheck = 10 * time.Second
	// testVolumeMaxGenerations caps the RAM disks mounted at once: the
	// current generation and one retired generation that still holds leases.
	// Each generation gets an equal share of the memory budget
	// (testVolumeGenerationBytes), so more generations would mean smaller
	// RAM disks. A live lease can hold hundreds of MB of build files, so two
	// is the most that keeps each one large enough.
	testVolumeMaxGenerations = 2
	// testVolumeGenerationLockWait bounds the wait for the generation lock,
	// which holders keep only to read and write one small file.
	testVolumeGenerationLockWait = 5 * time.Second
)

// TestVolume is the volume for test TMPDIRs (a RAM disk by default on macOS,
// or an operator-mounted static volume when Static is true). Dir holds the
// lock files, the current generation and per-lease owner PID files.
// MountPoint is short so that lease paths stay short. Every lease holds its
// generation's lock shared for its whole run; create and reclaim take it
// exclusive.
//
// With Rotate, the volume has generations: generation 0 is mounted at
// MountPoint with the lock file "lock" (the layout from before generations),
// and generation N at MountPoint-N with "lock-N". Dir/generation names the
// current one.
type TestVolume struct {
	Dir            string
	MountPoint     string
	LockTimeout    time.Duration
	ReclaimBytes   int64
	StaleLease     time.Duration
	DeadOwnerGrace time.Duration
	Static         bool
	Rotate         bool
	RotateCheck    time.Duration
	MaxGenerations int
	Now            func() time.Time
	ProcessAlive   func(int) bool
	// Create makes the volume and mounts it at the mount point. Detach
	// removes it (never by force). Mounted reports whether the volume is
	// mounted there, not just a directory. Resident returns the memory the
	// volume holds. Used returns the bytes in use on the mounted volume; nil
	// leaves used space unknown.
	Create   func(ctx context.Context, mountPoint string) error
	Detach   func(ctx context.Context, mountPoint string) error
	Mounted  func(mountPoint string) bool
	Resident func(mountPoint string) (int64, error)
	Used     func(mountPoint string) (int64, error)
}

// volumeUsedBytes is the space in use on the file system mounted at
// mountPoint, from statfs.
func volumeUsedBytes(mountPoint string) (int64, error) {
	var stat unix.Statfs_t
	if err := unix.Statfs(mountPoint, &stat); err != nil {
		return 0, err
	}
	return int64(stat.Blocks-stat.Bfree) * int64(stat.Bsize), nil
}

// usedMB is the space in use on generation gen in MiB, or 0 when unknown.
func (volume *TestVolume) usedMB(gen int64) int64 {
	if volume.Used == nil {
		return 0
	}
	used, err := volume.Used(volume.mountPointFor(gen))
	if err != nil || used < 0 {
		return 0
	}
	return used >> 20
}

// suppressVolumeDaemons creates Spotlight (.metadata_never_index) and FSEvents
// (.fseventsd/no_log) opt-out markers on a freshly mounted ephemeral test
// volume so background indexers do not churn or hold memory on test temp files.
func suppressVolumeDaemons(mountPoint string) {
	_ = os.WriteFile(filepath.Join(mountPoint, ".metadata_never_index"), nil, 0o600)
	fseventsDir := filepath.Join(mountPoint, ".fseventsd")
	if os.MkdirAll(fseventsDir, 0o700) == nil {
		_ = os.WriteFile(filepath.Join(fseventsDir, "no_log"), nil, 0o600)
	}
}

// NewStaticTestVolume returns a TestVolume backed by a pre-mounted dedicated
// volume (for example a dedicated physical APFS container) without ever
// invoking hdiutil or detaching it. It fails closed if mountPoint is not on a
// separate device from its parent directory.
func NewStaticTestVolume(lockDir, mountPoint string) *TestVolume {
	return &TestVolume{
		Dir:         lockDir,
		MountPoint:  filepath.Clean(mountPoint),
		LockTimeout: 30 * time.Second,
		StaleLease:  testVolumeStaleLease,
		Static:      true,
		Now:         time.Now,
		Create: func(context.Context, string) error {
			return errors.New("static test TMPDIR volume is not mounted")
		},
		Detach:   func(context.Context, string) error { return nil },
		Mounted:  mountedSeparateDevice,
		Resident: func(string) (int64, error) { return 0, nil },
		Used:     volumeUsedBytes,
	}
}

// TestVolumeForLimits selects the pre-mounted static volume when
// limits.TestTmpdirRoot is configured, otherwise the host default (RAM disk on
// macOS).
func TestVolumeForLimits(limits WorkLimits) *TestVolume {
	if root := strings.TrimSpace(limits.TestTmpdirRoot); root != "" {
		cache, err := os.UserCacheDir()
		if err != nil {
			return nil
		}
		return NewStaticTestVolume(filepath.Join(cache, "session-pressure", "test-volume"), root)
	}
	return DefaultTestVolume()
}

// mountedSeparateDevice reports whether path is an existing directory mounted
// on a different device from its parent directory.
func mountedSeparateDevice(path string) bool {
	resolved := filepath.Clean(path)
	if real, err := filepath.EvalSymlinks(resolved); err == nil {
		resolved = real
	}
	info, err := os.Stat(resolved)
	if err != nil || !info.IsDir() {
		return false
	}
	parent := filepath.Dir(resolved)
	if parent == resolved {
		return false
	}
	parentInfo, err := os.Stat(parent)
	if err != nil {
		return false
	}
	stat, ok1 := info.Sys().(*syscall.Stat_t)
	parentStat, ok2 := parentInfo.Sys().(*syscall.Stat_t)
	return ok1 && ok2 && stat.Dev != parentStat.Dev
}

// testVolumeGenerationBytes is the size of one RAM disk generation: an
// equal share of budget, the most memory the test volume may hold. APFS on a
// RAM disk keeps the memory of deleted files, so under steady churn a
// generation grows to its full size, and a live lease cannot move to the
// next one. The share keeps all generations that can be mounted at once
// within the budget.
func testVolumeGenerationBytes(budget int64, generations int) int64 {
	if generations > 1 {
		budget /= int64(generations)
	}
	return budget
}

// generationSuffix is "" for generation 0, so that generation 0 keeps the
// layout from before generations.
func generationSuffix(gen int64) string {
	if gen == 0 {
		return ""
	}
	return "-" + strconv.FormatInt(gen, 10)
}

func (volume *TestVolume) mountPointFor(gen int64) string {
	return volume.MountPoint + generationSuffix(gen)
}
func (volume *TestVolume) lockPathFor(gen int64) string {
	return filepath.Join(volume.Dir, "lock"+generationSuffix(gen))
}
func (volume *TestVolume) ownersDirFor(gen int64) string {
	return filepath.Join(volume.Dir, "owners"+generationSuffix(gen))
}
func (volume *TestVolume) ownerPathFor(gen int64, name string) string {
	return filepath.Join(volume.ownersDirFor(gen), name+".pid")
}
func (volume *TestVolume) generationPath() string { return filepath.Join(volume.Dir, "generation") }
func (volume *TestVolume) generationLockPath() string {
	return filepath.Join(volume.Dir, "generation.lock")
}
func (volume *TestVolume) rotateCheckPath() string { return filepath.Join(volume.Dir, "rotate-check") }

func (volume *TestVolume) rotateCheck() time.Duration {
	if volume.RotateCheck > 0 {
		return volume.RotateCheck
	}
	return testVolumeRotateCheck
}

func (volume *TestVolume) maxGenerations() int {
	if volume.MaxGenerations > 0 {
		return volume.MaxGenerations
	}
	return testVolumeMaxGenerations
}

// currentGeneration reads Dir/generation. A static volume, a volume without
// Rotate, or one with no readable generation file is at generation 0.
func (volume *TestVolume) currentGeneration() int64 {
	if !volume.Rotate || volume.Static {
		return 0
	}
	raw, err := os.ReadFile(volume.generationPath())
	if err != nil {
		return 0
	}
	gen, err := strconv.ParseInt(strings.TrimSpace(string(raw)), 10, 64)
	if err != nil || gen < 0 {
		return 0
	}
	return gen
}

// retireGeneration makes gen+1 the current generation if gen still is. It
// reports whether this call retired gen.
func (volume *TestVolume) retireGeneration(gen int64) (bool, error) {
	lock, err := os.OpenFile(volume.generationLockPath(), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return false, err
	}
	defer lock.Close()
	ctx, cancel := context.WithTimeout(context.Background(), testVolumeGenerationLockWait)
	defer cancel()
	if err := volume.lockUntil(ctx, lock, unix.LOCK_EX, volume.now().Add(testVolumeGenerationLockWait)); err != nil {
		return false, err
	}
	if volume.currentGeneration() != gen {
		return false, nil
	}
	next := volume.generationPath() + ".next-" + strconv.Itoa(os.Getpid())
	if err := os.WriteFile(next, []byte(strconv.FormatInt(gen+1, 10)+"\n"), 0o600); err != nil {
		return false, err
	}
	if err := os.Rename(next, volume.generationPath()); err != nil {
		_ = os.Remove(next)
		return false, err
	}
	return true, nil
}

// knownGenerations lists the generations that have a lock file, lowest
// first.
func (volume *TestVolume) knownGenerations() []int64 {
	entries, err := os.ReadDir(volume.Dir)
	if err != nil {
		return nil
	}
	var gens []int64
	for _, entry := range entries {
		name := entry.Name()
		if name == "lock" {
			gens = append(gens, 0)
			continue
		}
		if rest, ok := strings.CutPrefix(name, "lock-"); ok {
			if gen, err := strconv.ParseInt(rest, 10, 64); err == nil && gen > 0 {
				gens = append(gens, gen)
			}
		}
	}
	slices.Sort(gens)
	return gens
}

// mountedGenerations counts the generations whose RAM disk is mounted.
func (volume *TestVolume) mountedGenerations() int {
	count := 0
	for _, gen := range volume.knownGenerations() {
		if volume.Mounted(volume.mountPointFor(gen)) {
			count++
		}
	}
	return count
}

// rotateCheckDue lets one memory check through for each RotateCheck
// interval. Two leases that race may both check, which costs one more read.
func (volume *TestVolume) rotateCheckDue() bool {
	path := volume.rotateCheckPath()
	now := volume.now()
	if info, err := os.Stat(path); err == nil && now.Sub(info.ModTime()) < volume.rotateCheck() {
		return false
	}
	if file, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY, 0o600); err == nil {
		_ = file.Close()
	}
	return os.Chtimes(path, now, now) == nil
}

func (volume *TestVolume) deadOwnerGrace() time.Duration {
	if volume.DeadOwnerGrace > 0 {
		return volume.DeadOwnerGrace
	}
	return testVolumeDeadOwnerGrace
}

func (volume *TestVolume) isProcessAlive(pid int) bool {
	if volume.ProcessAlive != nil {
		return volume.ProcessAlive(pid)
	}
	return processAlive(pid)
}

func (volume *TestVolume) recordLeaseOwner(gen int64, name string, pid int) {
	if pid <= 0 || !leaseDirName.MatchString(name) {
		return
	}
	if os.MkdirAll(volume.ownersDirFor(gen), 0o700) == nil {
		_ = os.WriteFile(volume.ownerPathFor(gen, name), []byte(strconv.Itoa(pid)), 0o600)
	}
}

func (volume *TestVolume) leaseOwnerDead(gen int64, name string) bool {
	raw, err := os.ReadFile(volume.ownerPathFor(gen, name))
	if err != nil {
		return false
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(raw)))
	if err != nil || pid <= 0 {
		return false
	}
	return !volume.isProcessAlive(pid)
}

// leaseName is the directory name of one lease on the volume root.
func leaseName(operationID string) string {
	return operationID[:min(len(operationID), testVolumeLeaseIDLen)]
}

var leaseDirName = regexp.MustCompile(`^[0-9a-f]{12}$`)

// TestTmpdirLease is one test run's directory on the volume. It holds its
// generation's lock shared until Release.
type TestTmpdirLease struct {
	Dir        string
	Generation int64
	// UsedMB is the space in use on the generation when the lease started.
	UsedMB int64
	volume *TestVolume
	lock   *os.File
}

// testVolumeError carries the closed reason for an unavailable volume.
type testVolumeError struct {
	reason string
	err    error
}

func (e *testVolumeError) Error() string { return e.reason + ": " + e.err.Error() }
func (e *testVolumeError) Unwrap() error { return e.err }

func testVolumeFailure(reason string, err error) error {
	return &testVolumeError{reason: reason, err: err}
}

// Acquire makes a lease directory on the current generation's mounted
// volume. It creates the volume when it is not mounted. The reason says which
// of those it did.
func (volume *TestVolume) Acquire(ctx context.Context, operationID string) (*TestTmpdirLease, string, error) {
	if err := os.MkdirAll(volume.Dir, 0o700); err != nil {
		return nil, TestTmpdirReasonLeaseDirFailed, testVolumeFailure(TestTmpdirReasonLeaseDirFailed, err)
	}
	deadline := volume.now().Add(volume.LockTimeout)
	for attempt := 0; attempt < testVolumeAttempts; attempt++ {
		lease, reason, retired, err := volume.acquireGeneration(ctx, volume.currentGeneration(), operationID, deadline)
		if !retired {
			return lease, reason, err
		}
		// A lease retired the generation after it was read; take the new one.
	}
	return nil, TestTmpdirReasonNotMounted, testVolumeFailure(TestTmpdirReasonNotMounted,
		errors.New("test volume generation changed on every attempt"))
}

// acquireGeneration makes the lease on generation gen. retired is true when
// gen stopped being the current generation before the lease was made: no
// lease may start on a retired generation, and none may create one.
func (volume *TestVolume) acquireGeneration(ctx context.Context, gen int64, operationID string, deadline time.Time) (lease *TestTmpdirLease, reason string, retired bool, err error) {
	mountPoint := volume.mountPointFor(gen)
	if err := ownedMountPoint(mountPoint); err != nil {
		return nil, TestTmpdirReasonUnsafeMount, false, testVolumeFailure(TestTmpdirReasonUnsafeMount, err)
	}
	lock, err := os.OpenFile(volume.lockPathFor(gen), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, TestTmpdirReasonLockTimeout, false, testVolumeFailure(TestTmpdirReasonLockTimeout, err)
	}
	fail := func(reason string, err error) (*TestTmpdirLease, string, bool, error) {
		_ = lock.Close()
		return nil, reason, false, testVolumeFailure(reason, err)
	}
	leave := func() (*TestTmpdirLease, string, bool, error) {
		volume.leaveRetired(gen, lock)
		return nil, "", true, nil
	}
	reason = TestTmpdirReasonMounted
	mounted := false
	for attempt := 0; attempt < testVolumeAttempts && !mounted; attempt++ {
		if err := volume.lockUntil(ctx, lock, unix.LOCK_SH, deadline); err != nil {
			return fail(TestTmpdirReasonLockTimeout, err)
		}
		if volume.currentGeneration() != gen {
			return leave()
		}
		if volume.Mounted(mountPoint) {
			mounted = true
			break
		}
		if err := volume.lockUntil(ctx, lock, unix.LOCK_EX, deadline); err != nil {
			return fail(TestTmpdirReasonLockTimeout, err)
		}
		if volume.currentGeneration() != gen {
			return leave()
		}
		if !volume.Mounted(mountPoint) {
			if err := volume.Create(ctx, mountPoint); err != nil {
				return fail(TestTmpdirReasonCreateFailed, err)
			}
			reason = TestTmpdirReasonCreated
		}
		// The next pass takes the lock shared again and checks the mount
		// once more: a reclaim can detach between the two locks.
	}
	if !mounted {
		return fail(TestTmpdirReasonNotMounted, errors.New("test volume is not mounted after create"))
	}
	name := leaseName(operationID)
	dir := filepath.Join(mountPoint, name)
	used := volume.usedMB(gen)
	if err := os.Mkdir(dir, 0o700); err != nil {
		return fail(TestTmpdirReasonLeaseDirFailed, err)
	}
	volume.recordLeaseOwner(gen, name, os.Getpid())
	return &TestTmpdirLease{Dir: dir, Generation: gen, UsedMB: used, volume: volume, lock: lock}, reason, false, nil
}

// leaveRetired drops this process's hold on a retired generation. When no
// lease holds it any more, it detaches it, as its last lease out would have.
func (volume *TestVolume) leaveRetired(gen int64, lock *os.File) {
	defer lock.Close()
	if unix.Flock(int(lock.Fd()), unix.LOCK_EX|unix.LOCK_NB) == nil {
		_, _ = volume.reclaim(gen, false)
	}
}

func (volume *TestVolume) now() time.Time {
	if volume.Now != nil {
		return volume.Now()
	}
	return time.Now()
}

// lockUntil takes the lock without blocking past the deadline. Changing a
// held lock's mode releases it first, so two holders never deadlock on an
// upgrade.
func (volume *TestVolume) lockUntil(ctx context.Context, lock *os.File, how int, deadline time.Time) error {
	for {
		err := unix.Flock(int(lock.Fd()), how|unix.LOCK_NB)
		if err == nil {
			return nil
		}
		if !errors.Is(err, unix.EWOULDBLOCK) && !errors.Is(err, unix.EINTR) {
			return err
		}
		if !volume.now().Before(deadline) {
			return fmt.Errorf("test volume lock busy for %s", volume.LockTimeout)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(testVolumeLockPoll):
		}
	}
}

// TestVolumeReclaim is what the last lease out of a generation did, and,
// for a lease that was not the last one out, its Rotation check.
type TestVolumeReclaim struct {
	Ran            bool
	Generation     int64
	SweptDirs      int
	ResidentMB     int64
	MemoryPressure bool
	// Retired: the generation was retired before its last lease left.
	Retired      bool
	Detached     bool
	DetachFailed bool
	// RetiredDetached counts other retired generations that this reclaim
	// found without leases and detached.
	RetiredDetached int
	// UsedMB is the space in use on the generation when the releasing
	// lease ended, before its directory was removed.
	UsedMB   int64
	Rotation TestVolumeRotation
}

// TestVolumeRotation is a memory check of the current generation by a lease
// that was not the last one out. Reason is "" when nothing was found past
// the reclaim size.
type TestVolumeRotation struct {
	Reason     string
	Generation int64
	ResidentMB int64
	UsedMB     int64
}

// Reason is the closed reclaim reason, or "" when no reclaim ran.
func (reclaim TestVolumeReclaim) Reason() string {
	switch {
	case !reclaim.Ran:
		return ""
	case reclaim.DetachFailed:
		return TestVolumeReclaimDetachFailed
	case reclaim.Detached && reclaim.Retired:
		return TestVolumeReclaimRetired
	case reclaim.Detached && reclaim.MemoryPressure:
		return TestVolumeReclaimMemoryPressure
	case reclaim.Detached:
		return TestVolumeReclaimOverCap
	case reclaim.SweptDirs > 0:
		return TestVolumeReclaimStaleDirs
	}
	return TestVolumeReclaimKept
}

// Release removes the lease directory. When no other lease holds the
// generation, it also removes stale lease directories and detaches the
// volume when the generation is retired, past the reclaim size, or at any
// size when memory is short. When other leases hold it, a current generation
// past the reclaim size is retired, so that new leases start a new one.
func (lease *TestTmpdirLease) Release(memoryPressure bool) (TestVolumeReclaim, error) {
	defer lease.lock.Close()
	volume, gen := lease.volume, lease.Generation
	// The lease's own files are still there: this is the most the
	// generation held for this lease.
	used := volume.usedMB(gen)
	removeErr := os.RemoveAll(lease.Dir)
	_ = os.Remove(volume.ownerPathFor(gen, filepath.Base(lease.Dir)))
	// Exclusive without waiting: it only succeeds when this was the last
	// lease. Failing releases this lease's shared hold, which is fine here.
	if unix.Flock(int(lease.lock.Fd()), unix.LOCK_EX|unix.LOCK_NB) != nil {
		rotation := volume.rotate(gen)
		rotation.UsedMB = used
		return TestVolumeReclaim{Generation: gen, UsedMB: used, Rotation: rotation}, removeErr
	}
	reclaim, err := volume.reclaim(gen, memoryPressure)
	reclaim.UsedMB = used
	return reclaim, errors.Join(removeErr, err)
}

// rotate retires the current generation gen when its RAM disk holds more
// memory than the reclaim size, unless the most generations allowed are
// mounted. It checks at most once for each RotateCheck interval. A check
// that fails (no size, a busy generation lock) leaves the generation current:
// the last lease out still reclaims it.
func (volume *TestVolume) rotate(gen int64) TestVolumeRotation {
	if !volume.Rotate || volume.Static || volume.currentGeneration() != gen || !volume.rotateCheckDue() {
		return TestVolumeRotation{}
	}
	resident, err := volume.Resident(volume.mountPointFor(gen))
	if err != nil || resident <= volume.ReclaimBytes {
		return TestVolumeRotation{}
	}
	rotation := TestVolumeRotation{Generation: gen, ResidentMB: resident >> 20}
	if volume.mountedGenerations() >= volume.maxGenerations() {
		rotation.Reason = TestVolumeRotateGenerationCap
		return rotation
	}
	if retired, _ := volume.retireGeneration(gen); !retired {
		return TestVolumeRotation{}
	}
	rotation.Reason = TestVolumeRotateOverCap
	return rotation
}

// reclaim runs under the exclusive lock of generation gen.
func (volume *TestVolume) reclaim(gen int64, memoryPressure bool) (TestVolumeReclaim, error) {
	reclaim := TestVolumeReclaim{Generation: gen, MemoryPressure: memoryPressure}
	retired := volume.Rotate && !volume.Static && gen < volume.currentGeneration()
	reclaim.Retired = retired
	var errs []error
	mountPoint := volume.mountPointFor(gen)
	if !volume.Mounted(mountPoint) {
		if retired {
			volume.forgetGeneration(gen)
		}
		return reclaim, nil
	}
	reclaim.Ran = true
	entries, err := os.ReadDir(mountPoint)
	if err != nil {
		errs = append(errs, err)
	}
	now := volume.now()
	cutoff := now.Add(-volume.StaleLease)
	deadCutoff := now.Add(-volume.deadOwnerGrace())
	present := make(map[string]bool, len(entries))
	for _, entry := range entries {
		// The volume root also holds file system entries; only lease
		// directories are swept.
		if !entry.IsDir() || !leaseDirName.MatchString(entry.Name()) {
			continue
		}
		name := entry.Name()
		present[name] = true
		info, infoErr := entry.Info()
		if infoErr != nil {
			continue
		}
		stale := info.ModTime().Before(cutoff)
		deadOwner := info.ModTime().Before(deadCutoff) && volume.leaseOwnerDead(gen, name)
		if !stale && !deadOwner {
			continue
		}
		if err := os.RemoveAll(filepath.Join(mountPoint, name)); err != nil {
			errs = append(errs, err)
			continue
		}
		_ = os.Remove(volume.ownerPathFor(gen, name))
		delete(present, name)
		reclaim.SweptDirs++
	}
	if owners, oErr := os.ReadDir(volume.ownersDirFor(gen)); oErr == nil {
		for _, entry := range owners {
			if name, ok := strings.CutSuffix(entry.Name(), ".pid"); ok && !present[name] {
				_ = os.Remove(filepath.Join(volume.ownersDirFor(gen), entry.Name()))
			}
		}
	}
	if volume.Static {
		return reclaim, errors.Join(errs...)
	}
	resident, err := volume.Resident(mountPoint)
	if err != nil {
		errs = append(errs, err)
	}
	reclaim.ResidentMB = resident >> 20
	// Detach a retired generation at any size; no lease will start on it.
	// Detach the current one when the size is known to be over the cap, or
	// when memory is short whatever the size.
	if !retired && !memoryPressure && (err != nil || resident <= volume.ReclaimBytes) {
		reclaim.RetiredDetached = volume.detachRetired(gen)
		return reclaim, errors.Join(errs...)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	// Never force: a busy volume still has a test process with open files.
	if err := volume.Detach(ctx, mountPoint); err != nil {
		reclaim.DetachFailed = true
		reclaim.RetiredDetached = volume.detachRetired(gen)
		return reclaim, errors.Join(append(errs, err)...)
	}
	reclaim.Detached = true
	if retired {
		volume.forgetGeneration(gen)
	}
	reclaim.RetiredDetached = volume.detachRetired(gen)
	return reclaim, errors.Join(errs...)
}

// detachRetired detaches the retired generations, other than skip, that no
// lease holds: a lease that was killed, or one that found its generation
// retired while another lease still held it, leaves one mounted. It reports
// how many it detached. It never waits for a lock and never forces.
func (volume *TestVolume) detachRetired(skip int64) int {
	if !volume.Rotate || volume.Static {
		return 0
	}
	current := volume.currentGeneration()
	detached := 0
	for _, gen := range volume.knownGenerations() {
		if gen == skip || gen >= current {
			continue
		}
		lock, err := os.OpenFile(volume.lockPathFor(gen), os.O_RDWR, 0)
		if err != nil {
			continue
		}
		if unix.Flock(int(lock.Fd()), unix.LOCK_EX|unix.LOCK_NB) != nil {
			_ = lock.Close()
			continue
		}
		mountPoint := volume.mountPointFor(gen)
		if volume.Mounted(mountPoint) {
			ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
			err = volume.Detach(ctx, mountPoint)
			cancel()
			if err == nil {
				detached++
			}
		}
		if err == nil {
			volume.forgetGeneration(gen)
		}
		_ = lock.Close()
	}
	return detached
}

// forgetGeneration removes what a retired, detached generation left in Dir
// and its empty mount point. Generation 0 keeps its lock file and mount
// point, which builds from before generations still use.
func (volume *TestVolume) forgetGeneration(gen int64) {
	_ = os.RemoveAll(volume.ownersDirFor(gen))
	if gen == 0 {
		return
	}
	_ = os.Remove(volume.mountPointFor(gen))
	_ = os.Remove(volume.lockPathFor(gen))
}

// ownedMountPoint makes the mount point, or checks the one there: a
// directory of this user, not a link. It is in a shared temp directory.
func ownedMountPoint(path string) error {
	if err := os.Mkdir(path, 0o700); err != nil && !errors.Is(err, os.ErrExist) {
		return err
	}
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !info.IsDir() || !ok || int(stat.Uid) != os.Getuid() {
		return fmt.Errorf("mount point %s is not a directory of this user", path)
	}
	return nil
}

// testTmpdirDecision picks the placement before any volume work. applies is
// false for a run that is not a test lease.
func testTmpdirDecision(class WorkClass, mode string, environ []string) (placement TestTmpdirPlacement, reason string, applies bool) {
	if class != WorkClassTest && class != WorkClassExpressTest {
		return "", "", false
	}
	if mode == TestTmpdirModeInherit {
		return TestTmpdirOff, TestTmpdirReasonPolicy, true
	}
	if value, _ := environValue(environ, TestTmpdirEnv); value == TestTmpdirModeInherit {
		return TestTmpdirOff, TestTmpdirReasonEnv, true
	}
	if value, _ := environValue(environ, "TMPDIR"); !systemTempDir(value) {
		return TestTmpdirCaller, TestTmpdirReasonCallerTmpdir, true
	}
	// Go test binaries make t.TempDir under GOTMPDIR when it is set, so a
	// GOTMPDIR that the caller chose is a temp directory choice like TMPDIR.
	if value, _ := environValue(environ, "GOTMPDIR"); !systemTempDir(value) {
		return TestTmpdirCaller, TestTmpdirReasonCallerGotmpdir, true
	}
	return TestTmpdirIsolated, "", true
}

var darwinUserTempDir = regexp.MustCompile(`^(/private)?/var/folders/[^/]+/[^/]+/T/?$`)

// systemTempDir reports whether TMPDIR is unset or a system default, which
// means the caller did not choose it.
func systemTempDir(value string) bool {
	switch strings.TrimSuffix(value, "/") {
	case "", "/tmp", "/private/tmp", "/var/tmp", "/private/var/tmp":
		return true
	}
	return darwinUserTempDir.MatchString(value)
}

// environValue returns the first value of name, as the process environment
// does.
func environValue(environ []string, name string) (string, bool) {
	for _, entry := range environ {
		if key, value, found := strings.Cut(entry, "="); found && key == name {
			return value, true
		}
	}
	return "", false
}

func withEnvironValue(environ []string, name, value string) []string {
	return append(withoutEnvironValue(environ, name), name+"="+value)
}

// withoutEnvironValue removes every entry of name.
func withoutEnvironValue(environ []string, name string) []string {
	out := make([]string, 0, len(environ)+1)
	for _, entry := range environ {
		if key, _, found := strings.Cut(entry, "="); found && key == name {
			continue
		}
		out = append(out, entry)
	}
	return out
}

// testTmpdirSetup is one run's TMPDIR placement and, when isolated, its lease.
type testTmpdirSetup struct {
	placement   TestTmpdirPlacement
	reason      string
	environment []string
	lease       *TestTmpdirLease
}

// prepareTestTmpdir points a test lease's TMPDIR at its own directory on the
// test volume. Any failure keeps the caller's TMPDIR: the volume is an
// optimization and never blocks a run.
func prepareTestTmpdir(coordinator *WorkCoordinator, class WorkClass, operationID string, environment []string, stderr io.Writer) testTmpdirSetup {
	setup := testTmpdirSetup{environment: environment}
	if coordinator.TestVolume == nil {
		return setup
	}
	placement, reason, applies := testTmpdirDecision(class, coordinator.Limits.TestTmpdir, environment)
	if !applies {
		return setup
	}
	setup.placement, setup.reason = placement, reason
	report := TestTmpdirReport{Action: TestTmpdirActionLease}
	if placement == TestTmpdirIsolated && !coordinator.TestVolume.Static && coordinator.testVolumeMemoryPressure() {
		// Files on the RAM disk are memory. When memory is short they go to
		// the caller's TMPDIR instead.
		setup.placement, setup.reason = TestTmpdirUnavailable, TestTmpdirReasonMemoryPressure
	}
	if setup.placement == TestTmpdirIsolated {
		started := time.Now()
		ctx, cancel := context.WithTimeout(context.Background(), testTmpdirSetupLimit)
		lease, how, err := coordinator.TestVolume.Acquire(ctx, operationID)
		cancel()
		report.SetupMilliseconds = time.Since(started).Milliseconds()
		setup.reason = how
		if err != nil {
			setup.placement = TestTmpdirUnavailable
			fmt.Fprintln(stderr, "ndev session pressure: test TMPDIR volume unavailable; the run keeps the caller TMPDIR:", err)
		} else {
			setup.lease = lease
			setup.environment = isolatedTestEnvironment(environment, lease.Dir)
			report.Generation = lease.Generation
			report.UsedMB = lease.UsedMB
		}
	}
	report.Placement, report.Reason = setup.placement, setup.reason
	coordinator.notifyTestTmpdir(report)
	return setup
}

// isolatedTestEnvironment points TMPDIR at the lease directory and removes
// GOTMPDIR, which testTmpdirDecision only lets through empty or set to a
// system temp directory. Go test binaries make t.TempDir under GOTMPDIR when
// it is set, so a GOTMPDIR left on the caller's temp directory would keep
// every Go test temp file off the volume. Without it, Go temp files follow
// TMPDIR: test temp directories and the go command's build files both go to
// the lease directory and are removed with it.
func isolatedTestEnvironment(environment []string, leaseDir string) []string {
	return withEnvironValue(withoutEnvironValue(environment, "GOTMPDIR"), "TMPDIR", leaseDir)
}

// testVolumeMemoryPressure reports whether the latest fresh sample shows
// swap thrash, active swap-out at or above the warning rate, or free memory at
// or below the host's warning rung so the RAM disk drains instead of adding
// swap pressure.
func (coordinator *WorkCoordinator) testVolumeMemoryPressure() bool {
	snapshot, ok := NewTelemetryStore(coordinator.Dir).ReadLatest()
	if !ok || snapshot.Timestamp.IsZero() {
		return false
	}
	if coordinator.now().Sub(snapshot.Timestamp) > headroomSampleTTL {
		return false
	}
	return snapshotMemoryPressed(snapshot)
}

func snapshotMemoryPressed(snapshot Snapshot) bool {
	if snapshot.SwapThrashLatched {
		return true
	}
	policy := DefaultPolicy(snapshot.PhysicalMemoryMB)
	if snapshot.SwapIOAvailable && policy.Thresholds.SwapOutWarningMBPerSecond > 0 &&
		snapshot.SwapOutMBPerSecond >= policy.Thresholds.SwapOutWarningMBPerSecond {
		return true
	}
	if snapshot.PhysicalMemoryMB > 0 && policy.Thresholds.FreeWarningPercent > 0 &&
		float64(snapshot.FreePercent) <= policy.Thresholds.FreeWarningPercent {
		return true
	}
	return false
}

// release ends the lease and reports the reclaim when the last lease out ran
// one, or the rotation check when another lease found its generation past
// the reclaim size.
func (setup testTmpdirSetup) release(coordinator *WorkCoordinator, stderr io.Writer) {
	if setup.lease == nil {
		return
	}
	reclaim, err := setup.lease.Release(coordinator.testVolumeMemoryPressure())
	if err != nil {
		fmt.Fprintln(stderr, "ndev session pressure: release test TMPDIR:", err)
	}
	if reason := reclaim.Reason(); reason != "" {
		coordinator.notifyTestTmpdir(TestTmpdirReport{
			Action: TestTmpdirActionReclaim, Reason: reason, ResidentMB: reclaim.ResidentMB,
			SweptDirs: reclaim.SweptDirs, Detached: reclaim.Detached, Generation: reclaim.Generation,
			RetiredDetached: reclaim.RetiredDetached, UsedMB: reclaim.UsedMB,
		})
	}
	if rotation := reclaim.Rotation; rotation.Reason != "" {
		coordinator.notifyTestTmpdir(TestTmpdirReport{
			Action: TestTmpdirActionRotate, Reason: rotation.Reason, ResidentMB: rotation.ResidentMB,
			Generation: rotation.Generation, UsedMB: rotation.UsedMB,
		})
	}
}

func (coordinator *WorkCoordinator) notifyTestTmpdir(report TestTmpdirReport) {
	if coordinator.TestTmpdirNotifier != nil {
		coordinator.TestTmpdirNotifier(report)
	}
}

// WithTestVolume turns on the isolated test TMPDIR for this coordinator's
// runs. A nil volume (no support on this OS) leaves it off.
func (coordinator *WorkCoordinator) WithTestVolume(volume *TestVolume, notifier func(TestTmpdirReport)) *WorkCoordinator {
	coordinator.TestVolume = volume
	coordinator.TestTmpdirNotifier = notifier
	return coordinator
}
