package sessionpressurecmd

import (
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

func TestCLIAuditCacheRetainsShardsAcrossShorterWindowAndFailsClosedOnStatMutation(t *testing.T) {
	dir := t.TempDir()
	cachePath := filepath.Join(dir, "cli-audit-cache-v1.json")
	now := time.Date(2026, 11, 30, 18, 0, 0, 0, time.UTC)

	dayOld := filepath.Join(dir, "events-2026-11-26-s00.jsonl")
	dayYesterday := filepath.Join(dir, "events-2026-11-29-s00.jsonl")
	dayToday := filepath.Join(dir, "events-2026-11-30-s00.jsonl")

	writeShard := func(path, ts, event string) {
		t.Helper()
		line := `{"ts":"` + ts + `","event":"` + event + `","attrs":{"decision":"allow"}}` + "\n"
		if err := os.WriteFile(path, []byte(line), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	writeShard(dayOld, "2026-11-26T12:00:00Z", "toolguard.decision")
	writeShard(dayYesterday, "2026-11-29T12:00:00Z", "toolguard.decision")
	writeShard(dayToday, "2026-11-30T17:00:00Z", "toolguard.decision")

	allPaths := []string{dayOld, dayYesterday, dayToday}
	recentPaths := []string{dayToday}

	// 1. Cold 168h scan populates all 3 shards.
	_, counts168Cold, _, stats168Cold := scanCLIAuditPaths(cachePath, allPaths, now.Add(-168*time.Hour), now)
	if stats168Cold.Misses != 3 || stats168Cold.Hits != 0 || stats168Cold.WriteError {
		t.Fatalf("cold 168h stats = %+v, want 3 misses, 0 hits", stats168Cold)
	}
	if counts168Cold["toolguard.decision"] != 3 {
		t.Fatalf("cold 168h counts = %v, want 3", counts168Cold)
	}

	// 2. Subsequent 24h scan touches only today's shard; must NOT wipe older shards.
	_, counts24, _, stats24 := scanCLIAuditPaths(cachePath, recentPaths, now.Add(-24*time.Hour), now)
	if stats24.Hits != 1 || stats24.Misses != 0 || stats24.WriteError {
		t.Fatalf("24h stats = %+v, want 1 hit, 0 misses", stats24)
	}
	if counts24["toolguard.decision"] != 1 {
		t.Fatalf("24h counts = %v, want 1", counts24)
	}

	// 3. Warm 168h scan after 24h scan must hit all 3 shards (misses == 0)
	//    and must NOT re-hash immutable past-day shards (dayOld, dayYesterday).
	var mu sync.Mutex
	hashedPaths := map[string]int{}
	prevHook := onAuditFullDigest
	onAuditFullDigest = func(path string) {
		mu.Lock()
		hashedPaths[path]++
		mu.Unlock()
	}
	t.Cleanup(func() { onAuditFullDigest = prevHook })

	_, counts168Warm, _, stats168Warm := scanCLIAuditPaths(cachePath, allPaths, now.Add(-168*time.Hour), now)
	if stats168Warm.Misses != 0 || stats168Warm.Hits != 3 || stats168Warm.WriteError {
		t.Fatalf("warm 168h stats after 24h = %+v, want 3 hits, 0 misses", stats168Warm)
	}
	if counts168Warm["toolguard.decision"] != 3 {
		t.Fatalf("warm 168h counts = %v, want 3", counts168Warm)
	}
	if hashedPaths[dayOld] != 0 || hashedPaths[dayYesterday] != 0 {
		t.Fatalf("immutable past-day shards were unexpectedly re-hashed: %v", hashedPaths)
	}
	if hashedPaths[dayToday] != 1 {
		t.Fatalf("active today shard should still verify content digest, got %v", hashedPaths)
	}

	// 4. Fail closed on inode replacement with identical size, mtime, and mode.
	origInfo, err := os.Lstat(dayOld)
	if err != nil {
		t.Fatal(err)
	}
	replacement := filepath.Join(dir, "replacement.tmp")
	// Same exact byte length as original line, but different event name.
	newLine := `{"ts":"2026-11-26T12:00:00Z","event":"toolguard.replaced","attrs":{"decision":"deny"}}` + "\n"
	// Pad or adjust to exact same byte length as original.
	origBytes, err := os.ReadFile(dayOld)
	if err != nil {
		t.Fatal(err)
	}
	for len(newLine) < len(origBytes) {
		newLine = newLine[:len(newLine)-1] + " \n"
	}
	if len(newLine) != len(origBytes) {
		// Use same-length event string directly.
		newLine = `{"ts":"2026-11-26T12:00:00Z","event":"toolguard.mutated!","attrs":{"decision":"allow"}}` + "\n"
	}
	if len(newLine) != len(origBytes) {
		t.Fatalf("test fixture length mismatch: got %d want %d", len(newLine), len(origBytes))
	}
	if err := os.WriteFile(replacement, []byte(newLine), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(replacement, origInfo.ModTime(), origInfo.ModTime()); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(replacement, dayOld); err != nil {
		t.Fatal(err)
	}
	replacedInfo, err := os.Lstat(dayOld)
	if err != nil {
		t.Fatal(err)
	}
	if replacedInfo.Size() != origInfo.Size() || !replacedInfo.ModTime().Equal(origInfo.ModTime()) || replacedInfo.Mode() != origInfo.Mode() {
		t.Fatalf("replacement fixture did not preserve size/mtime/mode")
	}

	_, countsAfterInode, _, statsAfterInode := scanCLIAuditPaths(cachePath, allPaths, now.Add(-168*time.Hour), now)
	if statsAfterInode.Misses != 1 || statsAfterInode.Hits != 2 {
		t.Fatalf("after inode replacement stats = %+v, want 1 miss, 2 hits", statsAfterInode)
	}
	if countsAfterInode["toolguard.replaced"] != 1 || countsAfterInode["toolguard.decision"] != 2 {
		t.Fatalf("after inode replacement counts = %v, want replaced=1 decision=2", countsAfterInode)
	}

	// 5. Fail closed on mtime mutation on an immutable past-day shard.
	bumped := origInfo.ModTime().Add(2 * time.Second)
	if err := os.Chtimes(dayYesterday, bumped, bumped); err != nil {
		t.Fatal(err)
	}
	_, _, _, statsAfterMtime := scanCLIAuditPaths(cachePath, allPaths, now.Add(-168*time.Hour), now)
	if statsAfterMtime.Misses != 1 || statsAfterMtime.Hits != 2 {
		t.Fatalf("after mtime mutation stats = %+v, want 1 miss, 2 hits", statsAfterMtime)
	}

	// 6. Fail closed on mode mutation (group/world readable -> insecure).
	if err := os.Chmod(dayYesterday, 0o644); err != nil {
		t.Fatal(err)
	}
	resAfterMode, _, _, statsAfterMode := scanCLIAuditPaths(cachePath, allPaths, now.Add(-168*time.Hour), now)
	if statsAfterMode.Misses != 1 || resAfterMode.InsecureFiles != 1 {
		t.Fatalf("after mode mutation stats=%+v res=%+v, want 1 miss and 1 insecure file", statsAfterMode, resAfterMode)
	}
}

func TestCLIAuditCacheBoundaryDayHourlyBucketsExact(t *testing.T) {
	dir := t.TempDir()
	cachePath := filepath.Join(dir, "cli-audit-cache-v1.json")
	now := time.Date(2026, 12, 1, 12, 30, 0, 0, time.UTC)
	boundaryPath := filepath.Join(dir, "events-2026-11-24-s00.jsonl")
	raw := "" +
		`{"ts":"2026-11-24T11:15:00Z","event":"ev.before_hour","attrs":{"decision":"allow"}}` + "\n" +
		`{"ts":"2026-11-24T12:10:00Z","event":"ev.before_cutoff","attrs":{"decision":"allow"}}` + "\n" +
		`{"ts":"2026-11-24T12:45:00Z","event":"ev.after_cutoff","attrs":{"decision":"allow"}}` + "\n" +
		`{"ts":"2026-11-24T16:15:00Z","event":"ev.later_hour","attrs":{"decision":"allow"}}` + "\n"
	if err := os.WriteFile(boundaryPath, []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}

	since := now.Add(-168 * time.Hour) // 2026-11-24T12:30:00Z
	res1, counts1, _, stats1 := scanCLIAuditPaths(cachePath, []string{boundaryPath}, since, now)
	if stats1.Misses != 1 || res1.Rows != 4 || counts1["ev.after_cutoff"] != 1 || counts1["ev.later_hour"] != 1 || counts1["ev.before_cutoff"] != 0 || counts1["ev.before_hour"] != 0 {
		t.Fatalf("cold boundary scan mismatch: res=%+v counts=%v stats=%+v", res1, counts1, stats1)
	}

	// Second scan with a slightly advanced moving window must hit via hourly buckets with zero misses and zero full re-hashes.
	var hashCalls int
	prevHook := onAuditFullDigest
	onAuditFullDigest = func(string) { hashCalls++ }
	t.Cleanup(func() { onAuditFullDigest = prevHook })

	now2 := now.Add(5 * time.Minute)
	since2 := now2.Add(-168 * time.Hour) // 2026-11-24T12:35:00Z
	res2, counts2, _, stats2 := scanCLIAuditPaths(cachePath, []string{boundaryPath}, since2, now2)
	if stats2.Misses != 0 || stats2.Hits != 1 || hashCalls != 0 {
		t.Fatalf("warm boundary scan stats=%+v hashCalls=%d, want 1 hit, 0 misses, 0 hashes", stats2, hashCalls)
	}
	if res2.Rows != 4 || counts2["ev.after_cutoff"] != 1 || counts2["ev.later_hour"] != 1 || counts2["ev.before_cutoff"] != 0 || counts2["ev.before_hour"] != 0 {
		t.Fatalf("warm boundary scan counts mismatch: res=%+v counts=%v", res2, counts2)
	}
}
