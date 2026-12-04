//go:build darwin

package sessionpressure

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func TestRAMDiskMountOptionsIncludeNoAtimeAndSecurityFlags(t *testing.T) {
	opts := strings.Split(ramDiskMountOptions, ",")
	for _, want := range []string{"nobrowse", "nodev", "nosuid", "owners", "noatime"} {
		if !slices.Contains(opts, want) {
			t.Fatalf("ramDiskMountOptions %q missing %q", ramDiskMountOptions, want)
		}
	}
}

// TestRAMDiskVolumeLifecycle creates a real RAM disk. It runs only when
// SESSION_PRESSURE_RAMDISK_TEST=1, because it attaches a system disk device.
func TestRAMDiskGenerationsFitTheBudget(t *testing.T) {
	budget := int64(ramDiskBudgetBytes)
	physical, err := unix.SysctlUint64("hw.memsize")
	if err != nil || physical == 0 {
		t.Fatalf("hw.memsize: %d, %v", physical, err)
	}
	budget = min(budget, int64(physical/4))
	size := ramDiskSectors() * 512
	if size <= 0 || size*testVolumeMaxGenerations > budget {
		t.Fatalf("RAM disk %d bytes x %d generations exceeds the %d byte budget", size, testVolumeMaxGenerations, budget)
	}
	if size < budget/testVolumeMaxGenerations-512 {
		t.Fatalf("RAM disk %d bytes is smaller than its %d byte share", size, budget/testVolumeMaxGenerations)
	}
}

func TestRAMDiskVolumeLifecycle(t *testing.T) {
	if os.Getenv("SESSION_PRESSURE_RAMDISK_TEST") != "1" {
		t.Skip("set SESSION_PRESSURE_RAMDISK_TEST=1 to attach a real RAM disk")
	}
	volume := DefaultTestVolume()
	volume.Dir = t.TempDir()
	volume.MountPoint = filepath.Join(t.TempDir(), "mnt")
	t.Cleanup(func() {
		if volume.Mounted(volume.MountPoint) {
			ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
			defer cancel()
			_ = volume.Detach(ctx, volume.MountPoint)
		}
	})
	ctx := context.Background()
	lease, reason, err := volume.Acquire(ctx, "0123456789abcdef")
	if err != nil || reason != TestTmpdirReasonCreated {
		t.Fatalf("acquire reason=%q err=%v", reason, err)
	}
	if !volume.Mounted(volume.MountPoint) {
		t.Fatal("RAM disk is not mounted at the mount point")
	}
	info, err := os.Stat(volume.MountPoint)
	if err != nil || info.Mode().Perm() != 0o700 || int(info.Sys().(*syscall.Stat_t).Uid) != os.Getuid() {
		t.Fatalf("volume root %v %v", info, err)
	}
	file := filepath.Join(lease.Dir, "db")
	if err := os.WriteFile(file, make([]byte, 64<<20), 0o600); err != nil {
		t.Fatal(err)
	}
	handle, err := os.OpenFile(file, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	if err := handle.Sync(); err != nil {
		t.Fatal(err)
	}
	_ = handle.Close()
	resident, err := volume.Resident(volume.MountPoint)
	if err != nil || resident < 64<<20 {
		t.Fatalf("resident %d err %v, want at least the written file", resident, err)
	}
	second, reason, err := volume.Acquire(ctx, "fedcba9876543210")
	if err != nil || reason != TestTmpdirReasonMounted {
		t.Fatalf("second acquire reason=%q err=%v", reason, err)
	}
	if reclaim, err := second.Release(false); err != nil || reclaim.Ran {
		t.Fatalf("release with a lease held %+v %v", reclaim, err)
	}
	reclaim, err := lease.Release(true)
	if err != nil || !reclaim.Detached || reclaim.Reason() != TestVolumeReclaimMemoryPressure || reclaim.ResidentMB < 64 {
		t.Fatalf("last release %+v %v", reclaim, err)
	}
	if volume.Mounted(volume.MountPoint) {
		t.Fatal("RAM disk still mounted after the reclaim")
	}
}
