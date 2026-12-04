//go:build darwin

package sessionpressure

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

const (
	hdiutilPath   = "/usr/bin/hdiutil"
	newfsAPFSPath = "/sbin/newfs_apfs"
	diskutilPath  = "/usr/sbin/diskutil"
	// ramDiskBudgetBytes caps the memory of all RAM disk generations
	// together at the smaller of this and a quarter of physical memory. Each
	// generation gets an equal share. Memory is used only as files are
	// written.
	ramDiskBudgetBytes = 8 << 30
	// ramDiskVolumeWait bounds the wait for the new APFS volume to appear.
	ramDiskVolumeWait = 5 * time.Second
	// ramDiskMountOptions keep the volume out of Finder, avoid read-side atime
	// copy-on-write allocations in the RAM disk, and keep file owners so that
	// the 0700 lease directories stay private.
	ramDiskMountOptions = "nobrowse,nodev,nosuid,owners,noatime"
)

// DefaultTestVolume keeps the lock files under the user cache directory and
// mounts the RAM disk in /private/tmp, so that a lease path is shorter than
// the system TMPDIR and has no symbolic link in it. Generation N > 0 mounts at
// the same path with "-N" after it.
func DefaultTestVolume() *TestVolume {
	cache, err := os.UserCacheDir()
	if err != nil {
		return nil
	}
	return &TestVolume{
		Dir:            filepath.Join(cache, "session-pressure", "test-volume"),
		MountPoint:     fmt.Sprintf("/private/tmp/pressure-tests-%d", os.Getuid()),
		LockTimeout:    30 * time.Second,
		ReclaimBytes:   testVolumeReclaimBytes,
		StaleLease:     testVolumeStaleLease,
		Rotate:         true,
		RotateCheck:    testVolumeRotateCheck,
		MaxGenerations: testVolumeMaxGenerations,
		Now:            time.Now,
		Create:         createRAMDisk,
		Detach:         detachRAMDisk,
		Mounted:        ramDiskMounted,
		Resident:       ramDiskResident,
		Used:           volumeUsedBytes,
	}
}

func runDiskTool(ctx context.Context, name string, args ...string) (string, error) {
	command := exec.CommandContext(ctx, name, args...)
	var stdout, stderr bytes.Buffer
	command.Stdout, command.Stderr = &stdout, &stderr
	if err := command.Run(); err != nil {
		detail := strings.TrimSpace(stderr.String() + " " + stdout.String())
		if len(detail) > 200 {
			detail = detail[:200]
		}
		return "", fmt.Errorf("%s %s: %w: %s", filepath.Base(name), args[0], err, detail)
	}
	return stdout.String(), nil
}

var wholeDiskDevice = regexp.MustCompile(`^/dev/disk[0-9]+$`)

// ramDiskSectors is the size of one RAM disk generation in 512-byte sectors.
func ramDiskSectors() int64 {
	budget := int64(ramDiskBudgetBytes)
	if physical, err := unix.SysctlUint64("hw.memsize"); err == nil && physical > 0 {
		budget = min(budget, int64(physical/4))
	}
	return testVolumeGenerationBytes(budget, testVolumeMaxGenerations) / 512
}

// createRAMDisk attaches a RAM disk, makes an APFS volume on it owned by this
// user, and mounts it at the mount point. A failure after the attach detaches
// the RAM disk again so that its memory is not left behind.
func createRAMDisk(ctx context.Context, mountPoint string) (err error) {
	out, err := runDiskTool(ctx, hdiutilPath, "attach", "-nomount", fmt.Sprintf("ram://%d", ramDiskSectors()))
	if err != nil {
		return err
	}
	fields := strings.Fields(out)
	if len(fields) == 0 || !wholeDiskDevice.MatchString(fields[0]) {
		return fmt.Errorf("hdiutil attach gave no disk device: %q", strings.TrimSpace(out))
	}
	device := fields[0]
	defer func() {
		if err != nil {
			cleanup, cancel := context.WithTimeout(context.Background(), time.Minute)
			defer cancel()
			_, _ = runDiskTool(cleanup, hdiutilPath, "detach", device)
		}
	}()
	if _, err = runDiskTool(ctx, newfsAPFSPath, "-v", testVolumeName,
		"-U", fmt.Sprint(os.Getuid()), "-G", fmt.Sprint(os.Getgid()), device); err != nil {
		return err
	}
	volumeDevice, err := waitRAMDiskVolume(ctx, device)
	if err != nil {
		return err
	}
	if _, err = runDiskTool(ctx, diskutilPath, "mount", "-mountOptions", ramDiskMountOptions,
		"-mountPoint", mountPoint, volumeDevice); err != nil {
		return err
	}
	if err = os.Chmod(mountPoint, 0o700); err != nil {
		return err
	}
	suppressVolumeDaemons(mountPoint)
	return nil
}

// waitRAMDiskVolume finds the APFS volume that newfs_apfs made on the
// device. The container appears as a disk of its own shortly after.
func waitRAMDiskVolume(ctx context.Context, device string) (string, error) {
	deadline := time.Now().Add(ramDiskVolumeWait)
	for {
		images, err := ramDiskImages(ctx)
		if err == nil {
			if volume := apfsVolumeOn(images, device); volume != "" {
				return volume, nil
			}
		}
		if !time.Now().Before(deadline) {
			return "", errors.Join(fmt.Errorf("no APFS volume on %s", device), err)
		}
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-time.After(50 * time.Millisecond):
		}
	}
}

func ramDiskImages(ctx context.Context) ([]diskImageInfo, error) {
	out, err := runDiskTool(ctx, hdiutilPath, "info", "-plist")
	if err != nil {
		return nil, err
	}
	return parseDiskImages([]byte(out))
}

// detachRAMDisk detaches the RAM disk mounted at the mount point, which
// frees its memory. It never forces.
func detachRAMDisk(ctx context.Context, mountPoint string) error {
	_, err := runDiskTool(ctx, hdiutilPath, "detach", "-quiet", mountPoint)
	return err
}

// ramDiskMounted checks the mount itself. A mount point that is not mounted
// is a plain directory on the data volume, and temp files there would defeat
// the isolation.
func ramDiskMounted(mountPoint string) bool {
	var stat unix.Statfs_t
	if err := unix.Statfs(mountPoint, &stat); err != nil {
		return false
	}
	want := mountPoint
	if resolved, err := filepath.EvalSymlinks(mountPoint); err == nil {
		want = resolved
	}
	return unix.ByteSliceToString(stat.Mntonname[:]) == want && unix.ByteSliceToString(stat.Fstypename[:]) == "apfs"
}

// ramDiskResident is the memory of the process that serves the RAM disk
// mounted at the mount point.
func ramDiskResident(mountPoint string) (int64, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	images, err := ramDiskImages(ctx)
	if err != nil {
		return 0, err
	}
	resolved := mountPoint
	if real, err := filepath.EvalSymlinks(mountPoint); err == nil {
		resolved = real
	}
	pid := ramDiskServer(images, resolved)
	if pid <= 0 {
		return 0, fmt.Errorf("no RAM disk is mounted at %s", mountPoint)
	}
	kb, ok := processRSSKB(pid)
	if !ok {
		return 0, fmt.Errorf("read the memory of RAM disk process %d", pid)
	}
	return kb << 10, nil
}
